package checkcluster_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/hack/checkcluster/internal/checkcluster"
	"github.com/jhoblitt/rgw-go/hack/internal/specrun"
	"github.com/jhoblitt/rgw-go/internal/testutil/checkrun"
)

// all are the packages a checkout has for the patterns to pick from.
var all = []string{"internal/cls/gc", "internal/cls/lock", "internal/driver", "internal/s3"}

var _ = Describe("the packages of a run", func() {
	It("are those whose test files name the label", func() {
		// In full, it would make this package one of them.
		label := checkcluster.Marker
		root := GinkgoT().TempDir()
		for name, src := range map[string]string{
			"internal/a/a_test.go":          `var _ = Describe("a", ` + label + `, f)`,
			"internal/a/b_test.go":          `var _ = Describe("b", ` + label + `, f)`,
			"internal/a/c/c_test.go":        `var _ = Describe("c", ` + label + `, f)`,
			"internal/unit/unit_test.go":    `var _ = Describe("unit", f)`,
			"internal/a/testdata/x_test.go": label,
			"internal/lib/lib.go":           `// ` + label,
			".cache/y_test.go":              label,
		} {
			Expect(os.MkdirAll(filepath.Join(root, filepath.Dir(name)), 0o755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(root, name), []byte(src), 0o600)).To(Succeed())
		}
		Expect(checkcluster.ClusterPackages(root)).To(Equal([]string{"internal/a", "internal/a/c"}))
	})

	DescribeTable("are picked by pattern", func(patterns, want, none []string) {
		picked, left, err := checkcluster.Pick(all, patterns)
		Expect(err).NotTo(HaveOccurred())
		Expect(picked).To(Equal(want))
		Expect(left).To(Equal(none))
	},
		Entry("all, by default", nil, all, nil),
		Entry("one, as go names it", []string{"./internal/s3"}, []string{"internal/s3"}, nil),
		Entry("a tree", []string{"internal/cls/..."}, []string{"internal/cls/gc", "internal/cls/lock"}, nil),
		Entry("everything", []string{"./..."}, all, nil),
		Entry("one twice", []string{"./internal/s3", "./internal/s3/"}, []string{"internal/s3"}, nil),
		Entry("one beside one that has no cluster spec", []string{"./internal/s3", "./internal/acl"}, []string{"internal/s3"}, []string{"./internal/acl"}),
	)

	It("are an error when the patterns leave none", func() {
		_, _, err := checkcluster.Pick(all, []string{"./internal/acl"})
		Expect(err).To(MatchError(checkcluster.ErrNoSpecs))
	})
})

// sound are the facts of a cluster of the release that is fit to run specs on:
// what its monitors answered, and the rest made up.
func sound(release string) checkcluster.Facts {
	GinkgoHelper()
	answered := func(name string) string {
		data, err := os.ReadFile(filepath.Join("testdata", release+"-"+name))
		Expect(err).NotTo(HaveOccurred())
		return string(data)
	}
	return checkcluster.Facts{FSID: "f", Harness: "h", Used: 0.1, Versions: answered("versions.json"), OSDDump: answered("osd-dump.json")}
}

var _ = Describe("the health check's judgement", func() {
	judge := func(change func(*checkcluster.Facts)) checkcluster.Health {
		GinkgoHelper()
		f := sound("squid")
		change(&f)
		h, err := checkcluster.Judge("f", "19.2.7", "h", f)
		Expect(err).NotTo(HaveOccurred())
		return h
	}
	// replace changes what the monitors answered in one place.
	replace := func(answer *string, old, with string) {
		GinkgoHelper()
		changed := regexp.MustCompile(old)
		Expect(changed.FindAllString(*answer, -1)).To(HaveLen(1), old)
		*answer = changed.ReplaceAllString(*answer, with)
	}

	DescribeTable("passes the cluster the checkout pins", func(release, version string) {
		Expect(checkcluster.Judge("f", version, "h", sound(release))).To(BeZero())
	},
		Entry("of Squid", "squid", "19.2.7"),
		Entry("of Tentacle", "tentacle", "20.2.4"),
	)

	DescribeTable("names why no run can use it", func(change func(*checkcluster.Facts), want string) {
		Expect(judge(change).Broken).To(MatchError(ContainSubstring(want)))
	},
		Entry("another cluster at the address", func(f *checkcluster.Facts) { f.FSID = "g" }, "it was replaced"),
		Entry("no OSD", func(f *checkcluster.Facts) { replace(&f.Versions, `"osd":\{[^}]*\}`, `"osd":{}`) }, "no OSD reports a version"),
		Entry("an OSD that is down", func(f *checkcluster.Facts) { replace(&f.OSDDump, `"up":1`, `"up":0`) }, "osd.0 is not up and in"),
		Entry("a full one", func(f *checkcluster.Facts) { f.Used = 0.85 }, "85 % of its space is used"),
		Entry("a host with no room for its disk", func(f *checkcluster.Facts) { f.Room = new(uint64(200 << 20)) }, "the host has 200 MiB left"),
		Entry("an OSD that is out, on one built from other values", func(f *checkcluster.Facts) {
			f.Harness = "old"
			replace(&f.OSDDump, `"in":1`, `"in":0`)
		}, "osd.0 is not up and in"),
	)

	It("tells a sound cluster built from other chart values from a broken one", func() {
		h := judge(func(f *checkcluster.Facts) { f.Harness = "old" })
		Expect(h.Broken).NotTo(HaveOccurred())
		Expect(h.Other).To(MatchError(ContainSubstring("built from other hack/rooket values")))
	})

	DescribeTable("tells a sound cluster of another Ceph version from a broken one", func(pinned string) {
		h, err := checkcluster.Judge("f", pinned, "h", sound("squid"))
		Expect(err).NotTo(HaveOccurred())
		Expect(h.Broken).NotTo(HaveOccurred())
		Expect(h.Other).To(MatchError(ContainSubstring(`its osd daemons run "ceph version 19.2.7 (`)))
	},
		Entry("of another release", "20.2.4"),
		Entry("that the pinned one only begins", "19.2"),
	)

	It("leaves a cluster that runs use, up to the share at which they stop", func() {
		Expect(judge(func(f *checkcluster.Facts) { f.Used = 0.84 })).To(BeZero())
	})
})

var errProbe = errors.New("a probe object took over 5s")

var _ = Describe("the watch over the cluster while the specs run", func() {
	const every = time.Millisecond

	// untilStopped is a run that hangs, as one on a full cluster does.
	untilStopped := func(ctx context.Context) error {
		<-ctx.Done()
		return errors.New("signal: interrupt")
	}

	It("stops a run at once when the disk is full, and says so", func(ctx SpecContext) {
		var looks atomic.Int32
		err := checkcluster.Watched(ctx, every, func(context.Context) error {
			looks.Add(1)
			return fmt.Errorf("%w: 90 %% of its space is used", checkcluster.ErrFull)
		}, untilStopped)
		Expect(err).To(MatchError(checkcluster.ErrStopped))
		Expect(err).To(MatchError(ContainSubstring("the cluster's disk is full: 90 % of its space is used")))
		Expect(looks.Load()).To(BeEquivalentTo(1))
	}, SpecTimeout(10*time.Second))

	It("stops a run whose cluster leaves three looks in a row unanswered", func(ctx SpecContext) {
		var looks atomic.Int32
		err := checkcluster.Watched(ctx, every, func(context.Context) error {
			if looks.Add(1) == 3 {
				return nil
			}
			return errProbe
		}, untilStopped)
		Expect(err).To(MatchError(checkcluster.ErrStopped))
		Expect(err).To(MatchError(errProbe))
		Expect(looks.Load()).To(BeEquivalentTo(6), "the third look, which passes, starts the count again")
	}, SpecTimeout(10*time.Second))

	It("leaves the run's own error alone", func(ctx SpecContext) {
		errSpecs := errors.New("exit status 1")
		err := checkcluster.Watched(ctx, every, func(context.Context) error { return nil }, func(context.Context) error { return errSpecs })
		Expect(err).To(Equal(errSpecs))
	}, SpecTimeout(10*time.Second))
})

var _ = Describe("what a run may write and removes", func() {
	It("gives the client its two pools, and its namespaces of the aligned ones, alone", func() {
		Expect(checkcluster.Caps("r")).To(Equal([]string{"mon", "allow r", "osd", "allow rwx pool=r.meta, allow rwx pool=r.data, " +
			"allow rwx pool=rgw-go-align-3 namespace=r.*, allow rwx pool=rgw-go-align-8 namespace=r.*, allow rwx pool=rgw-go-align-32 namespace=r.*"}))
	})

	DescribeTable("names the cluster to hack/rooket's scripts by its suffix", func(name, want string) {
		Expect(checkcluster.Suffix(name, "squid")).To(Equal(want))
	},
		Entry("the shared one", "rgw-go-squid-shared", "shared"),
		Entry("a checkout's own", "rgw-go-squid", ""),
	)

	It("takes a run over three hours old for dead if its lease is free, and nothing else", func() {
		now := time.Unix(1766500000, 0)
		old, live := checkrun.NewRun(now.Add(-3*time.Hour-time.Second)), checkrun.NewRun(now.Add(-3*time.Hour))
		names := []string{"rgw-go-test", ".mgr", "client.admin", "client.rgw.a", checkrun.MetaPool(live), checkrun.Client(live)}
		left := append(checkrun.Pools(old), checkrun.Client(old))
		Expect(checkcluster.Dead(append(names, left...), now)).To(Equal(left))
	})

	DescribeTable("reads the cluster's age as either release prints it", func(s string) {
		Expect(checkcluster.ParseCephTime(s)).To(BeTemporally("==", time.Date(2026, 12, 23, 19, 37, 12, 123456000, time.UTC)))
	},
		Entry("with Z", "2026-12-23T19:37:12.123456Z"),
		Entry("with an offset", "2026-12-23T19:37:12.123456+0000"),
	)
})

var _ = Describe("what the specs left in the run's pools", func() {
	var suites []specrun.Suite
	BeforeEach(func() {
		result := func(text, ns string) specrun.Result {
			return specrun.Result{Package: "internal/op", Text: text, Output: "x\n" + checkrun.NamespaceLine(ns) + "\ny\n"}
		}
		suites = []specrun.Suite{{Package: "internal/op", Results: []specrun.Result{result("a put", "aaaa"), result("a copy", "bbbb")}}}
	})

	It("is no error when it is nothing", func() {
		Expect(checkcluster.Blame(nil, suites)).To(Succeed())
	})

	It("is laid to the specs whose namespaces hold it", func() {
		err := checkcluster.Blame([]checkcluster.Object{
			{Pool: "r.meta", NS: "bbbb.default.rgw.buckets.index", OID: ".dir.m.1"},
			{Pool: checkrun.AlignedPool(3 << 20), NS: checkrun.Namespace(checkrun.NewRun(time.Now()), "bbbb.default.rgw.buckets.data"), OID: "m_k"},
			{Pool: "r.meta", NS: "aaaa", OID: "o"},
			{Pool: "r.meta", OID: "stray"},
			{Pool: "r.meta", NS: "cccc", OID: "lost"},
		}, suites)
		Expect(err).To(MatchError(checkcluster.ErrLeft))
		Expect(err).To(MatchError(And(
			ContainSubstring("5 of them"),
			ContainSubstring(`2 by internal/op: a copy, such as ".dir.m.1" in namespace "bbbb.default.rgw.buckets.index" of r.meta`),
			ContainSubstring(`1 by internal/op: a put, such as "o"`),
			ContainSubstring(`1 by a spec that used no namespace, such as "stray"`),
			ContainSubstring(`1 by a spec the report does not name, such as "lost"`),
		)))
	})

	It("names twenty namespaces and counts the rest", func() {
		var objects []checkcluster.Object
		for i := range 23 {
			objects = append(objects, checkcluster.Object{Pool: "r.meta", NS: fmt.Sprintf("n%02d", i), OID: "o"})
		}
		err := checkcluster.Blame(objects, suites)
		Expect(err).To(MatchError(And(ContainSubstring("23 of them"), ContainSubstring(`"n19"`), Not(ContainSubstring(`"n20"`)), ContainSubstring("and in 3 namespaces more"))))
	})
})

var _ = Describe("the process slots", func() {
	var l checkcluster.Locks

	BeforeEach(func() { l = checkcluster.NewLocks(GinkgoT().TempDir()) })
	take := func(ctx context.Context, n int) func() {
		GinkgoHelper()
		release, err := l.Slots(ctx, n, func([]string) {})
		Expect(err).NotTo(HaveOccurred())
		return release
	}

	It("run two runs of half of them at once, and a third only when one ends", func(ctx SpecContext) {
		first := take(ctx, checkcluster.Slots/2)
		second := take(ctx, checkcluster.Slots/2)
		waiting, third := make(chan struct{}), make(chan func())
		go func() {
			defer GinkgoRecover()
			release, err := l.Slots(ctx, 4, func([]string) { close(waiting) })
			Expect(err).NotTo(HaveOccurred())
			third <- release
		}()
		Eventually(waiting).Should(BeClosed())
		Consistently(third).WithTimeout(500 * time.Millisecond).ShouldNot(Receive())
		first()
		var release func()
		Eventually(third).WithTimeout(5 * time.Second).Should(Receive(&release))
		second()
		release()
	})

	It("serve a run that waits for many before a later one that needs few", func(ctx SpecContext) {
		held := take(ctx, checkcluster.Slots-2)
		big, bigWaits := make(chan func()), make(chan struct{})
		go func() {
			defer GinkgoRecover()
			release, err := l.Slots(ctx, 4, func([]string) { close(bigWaits) })
			Expect(err).NotTo(HaveOccurred())
			big <- release
		}()
		Eventually(bigWaits).Should(BeClosed())
		small, smallWaits := make(chan func()), make(chan struct{})
		go func() {
			defer GinkgoRecover()
			release, err := l.Slots(ctx, 1, func([]string) { close(smallWaits) })
			Expect(err).NotTo(HaveOccurred())
			small <- release
		}()
		Eventually(smallWaits).Should(BeClosed())
		Consistently(small).WithTimeout(500*time.Millisecond).ShouldNot(Receive(), "two slots are free, and the run ahead waits for four")
		held()
		var releaseBig, releaseSmall func()
		Eventually(big).WithTimeout(5 * time.Second).Should(Receive(&releaseBig))
		Eventually(small).WithTimeout(5 * time.Second).Should(Receive(&releaseSmall))
		releaseBig()
		releaseSmall()
	})

	It("stay with a child that outlives its run, whether the run was killed or let go of them", func(ctx SpecContext) {
		held, err := l.Files(ctx, 1)
		Expect(err).NotTo(HaveOccurred())
		child := exec.CommandContext(ctx, "sleep", "60")
		child.ExtraFiles = held
		Expect(child.Start()).To(Succeed())
		checkcluster.LetGo(held)
		Expect(l.Idle()).To(BeNil())
		Expect(child.Process.Kill()).To(Succeed())
		Expect(child.Wait()).To(HaveOccurred())
		release, err := l.Idle()
		Expect(err).NotTo(HaveOccurred())
		Expect(release).NotTo(BeNil())
		release()
	})

	It("name the process that holds them, whatever a killed one left there", func(ctx SpecContext) {
		dir := GinkgoT().TempDir()
		slot := filepath.Join(dir, "rgw-go-check.c.slot0")
		Expect(os.WriteFile(slot, []byte("pid 1234567 in /a/directory/longer/than/any/other"+strings.Repeat("/longer", 40)), 0o600)).To(Succeed())
		release, err := checkcluster.NewLocks(dir).Slots(ctx, 1, func([]string) {})
		Expect(err).NotTo(HaveOccurred())
		defer release()
		wd, err := os.Getwd()
		Expect(err).NotTo(HaveOccurred())
		Expect(os.ReadFile(slot)).To(BeEquivalentTo(fmt.Sprintf("pid %d in %s", os.Getpid(), wd)))
	})

	It("give up when the caller does", func(ctx SpecContext) {
		held := take(ctx, checkcluster.Slots)
		defer held()
		short, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		defer cancel()
		Expect(l.Slots(short, 1, func([]string) {})).Error().To(MatchError(context.DeadlineExceeded))
	})

	It("are all given to a builder", func() {
		script, err := os.ReadFile("../../../rooket/in-builder.sh")
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.Count(string(script), fmt.Sprintf("slot{0..%d}", checkcluster.Slots-1))).To(Equal(2))
	})

	It("refuse more than the cluster has", func(ctx SpecContext) {
		Expect(l.Slots(ctx, checkcluster.Slots+1, func([]string) {})).Error().To(MatchError(ContainSubstring("a cluster runs 1 to 16")))
		Expect(l.Slots(ctx, 0, func([]string) {})).Error().To(HaveOccurred())
	})

	It("are all taken by who asks for an idle cluster, and none while a run holds one", func(ctx SpecContext) {
		held := take(ctx, 1)
		Expect(l.Idle()).To(BeNil())
		held()
		release, err := l.Idle()
		Expect(err).NotTo(HaveOccurred())
		Expect(release).NotTo(BeNil())
		release()
		take(ctx, checkcluster.Slots)()
	})
})

var _ = DescribeTable("a broken cluster's remedy is the target that replaces that cluster",
	func(name, remedy string) { Expect(checkcluster.Remedy(name, "squid")).To(Equal(remedy)) },
	Entry("the shared one", "rgw-go-squid-shared", "make cluster-shared RELEASE=squid looks at it, and replaces it when it is broken"),
	Entry("the checkout's own", "rgw-go-squid", "make cluster-down cluster-up RELEASE=squid replaces it"),
)

var _ = Describe("a run's results", func() {
	It("start empty and belong to one run at a time", func() {
		dir := filepath.Join(GinkgoT().TempDir(), "squid")
		Expect(os.MkdirAll(dir, 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, "run.json"), nil, 0o600)).To(Succeed())
		done, err := checkcluster.Claim(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(os.ReadDir(dir)).To(BeEmpty())
		Expect(checkcluster.Claim(dir)).Error().To(MatchError(ContainSubstring("another run in this checkout")))
		done()
		done, err = checkcluster.Claim(dir)
		Expect(err).NotTo(HaveOccurred())
		done()
	})
})

var _ = Describe("Run", func() {
	run := func(ctx context.Context, args ...string) error {
		var out bytes.Buffer
		return checkcluster.Run(ctx, args, nil, &out, &out)
	}

	It("asks for a release", func(ctx SpecContext) {
		Expect(run(ctx, "run", "--release", "reef")).To(MatchError(ContainSubstring(`--release is squid or tentacle, not "reef"`)))
	})

	DescribeTable("refuses a value from the environment that is not of its flag's kind", func(ctx SpecContext, command, name, value string) {
		GinkgoT().Setenv(name, value)
		Expect(run(ctx, command, "--release", "squid")).To(MatchError(ContainSubstring(name)))
	},
		Entry("PROCS=many", "run", "CHECKCLUSTER_PROCS", "many"),
		Entry("PART=4/3", "run", "CHECKCLUSTER_PART", "4/3"),
		Entry("REPLACE=yes", "shared", "CHECKCLUSTER_REPLACE", "yes"),
		Entry("a time without a unit", "run", "CHECKCLUSTER_TIMEOUT", "30"),
	)

	It("fails without a cluster, says how to get one, and looks for no other", func(ctx SpecContext) {
		root := GinkgoT().TempDir()
		pins := filepath.Join(root, "hack", "rooket", "pins.sh")
		Expect(os.MkdirAll(filepath.Dir(pins), 0o755)).To(Succeed())
		Expect(os.WriteFile(pins, []byte("#!/bin/sh\necho '{\"cluster\":\"rgw-go-squid\",\"out\":\""+root+"/out\"}'\n"), 0o700)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(root, "go.mod"), nil, 0o600)).To(Succeed())
		GinkgoT().Chdir(root)
		GinkgoT().Setenv("CEPH_CONF", "/etc/ceph/ceph.conf")
		GinkgoT().Setenv("RGW_GO_CLUSTER", "")
		err := run(ctx, "run", "--release", "squid")
		Expect(err).To(MatchError(And(ContainSubstring("no cluster to run on, and no spec ran"),
			ContainSubstring("make cluster-shared RELEASE=squid"), ContainSubstring("make cluster-up RELEASE=squid"))))
		_, set := os.LookupEnv("CEPH_CONF")
		Expect(set).To(BeFalse(), "librados would read the caller's ceph.conf")
	})
})
