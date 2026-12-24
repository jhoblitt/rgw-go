package rooket_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// libRun runs body in bash with lib.sh sourced, under errexit and pipefail
// as the scripts source it, with args as its positional parameters, and
// returns what it printed and how it exited.
func libRun(ctx context.Context, body string, args ...string) (stdout, stderr string, err error) {
	GinkgoHelper()
	lib, err := filepath.Abs("lib.sh")
	Expect(err).NotTo(HaveOccurred())
	cmd := exec.CommandContext(ctx, "bash", append([]string{
		"-c",
		`set -euo pipefail; script=spec; here=$(dirname "$0"); source "$0"; ` + body, lib,
	}, args...)...)
	var errOut strings.Builder
	cmd.Stderr = &errOut
	out, err := cmd.Output()
	return string(out), errOut.String(), err
}

// libLines runs body as libRun does, and returns the lines it printed once
// it has exited 0.
func libLines(ctx context.Context, body string, args ...string) []string {
	GinkgoHelper()
	out, stderr, err := libRun(ctx, body, args...)
	Expect(err).NotTo(HaveOccurred(), "%s: %s", body, stderr)
	return strings.Split(strings.TrimSuffix(out, "\n"), "\n")
}

var _ = Describe("use_release", func() {
	DescribeTable("names the release's cluster", func(ctx SpecContext, suffix, want string) {
		Expect(libLines(ctx, `export RGW_GO_CLUSTER=$1; use_release squid; echo "$ROOKET_NAME"`, suffix)).To(Equal([]string{want}))
	},
		Entry("by the release alone", "", "rgw-go-squid"),
		Entry("ended by RGW_GO_CLUSTER", "c16", "rgw-go-squid-c16"),
	)

	DescribeTable("keeps the shared cluster's client config apart from that of the checkout's own", func(ctx SpecContext, suffix, want string) {
		Expect(libLines(ctx, `export RGW_GO_CLUSTER=$1; use_release squid; echo "${out#"$here"/}"`, suffix)).To(Equal([]string{want}))
	},
		Entry("the checkout's own", "", "out/squid"),
		Entry("the checkout's own by name", "c16", "out/squid"),
		Entry("the shared one", "shared", "out/shared/squid"),
	)

	DescribeTable("refuses an RGW_GO_CLUSTER that is no name", func(ctx SpecContext, suffix string) {
		_, stderr, err := libRun(ctx, `export RGW_GO_CLUSTER=$1; use_release squid`, suffix)
		Expect(err).To(HaveOccurred())
		Expect(stderr).To(ContainSubstring("RGW_GO_CLUSTER is up to 16 lower-case letters and digits"))
	},
		Entry("a path", "../x"), Entry("an upper-case letter", "C16"), Entry("too long", strings.Repeat("a", 17)),
	)
})

var _ = Describe("refuse_other_cluster", func() {
	const body = `out=$1; ROOKET_NAME=rgw-go-squid-c16; refuse_other_cluster`

	DescribeTable("passes", func(ctx SpecContext, held string) {
		out := GinkgoT().TempDir()
		if held != "" {
			Expect(os.WriteFile(filepath.Join(out, "cluster"), []byte(held), 0o600)).To(Succeed())
		}
		_, stderr, err := libRun(ctx, body, out)
		Expect(err).NotTo(HaveOccurred(), stderr)
	},
		Entry("over the cluster's own config", "rgw-go-squid-c16\n"),
		Entry("when none is recorded", ""),
	)

	It("names the cluster whose config it is", func(ctx SpecContext) {
		out := GinkgoT().TempDir()
		Expect(os.WriteFile(filepath.Join(out, "cluster"), []byte("rgw-go-squid\n"), 0o600)).To(Succeed())
		_, stderr, err := libRun(ctx, body, out)
		Expect(err).To(HaveOccurred())
		Expect(stderr).To(ContainSubstring("belongs to the cluster rgw-go-squid, not rgw-go-squid-c16"))
	})

	DescribeTable("stops a script before it acts", func(ctx SpecContext, script string) {
		dir := GinkgoT().TempDir()
		for _, f := range []string{"lib.sh", script} {
			b, err := os.ReadFile(f)
			Expect(err).NotTo(HaveOccurred())
			Expect(os.WriteFile(filepath.Join(dir, f), b, 0o700)).To(Succeed()) //nolint:gosec // it must run
		}
		held := filepath.Join(dir, "out", "squid", "cluster")
		Expect(os.MkdirAll(filepath.Dir(held), 0o700)).To(Succeed())
		Expect(os.WriteFile(held, []byte("rgw-go-squid-c16\n"), 0o600)).To(Succeed())
		cmd := exec.CommandContext(ctx, filepath.Join(dir, script), "squid") //nolint:gosec // the copied script
		cmd.Env = append(os.Environ(), "ROOKET=/bin/false")
		out, err := cmd.CombinedOutput()
		Expect(err).To(HaveOccurred())
		Expect(string(out)).To(ContainSubstring("belongs to the cluster rgw-go-squid-c16"))
		Expect(held).To(BeAnExistingFile())
	},
		Entry("up.sh", "up.sh"), Entry("down.sh", "down.sh"),
	)

	DescribeTable("lets down.sh take a cluster down that others may use", func(ctx SpecContext, held bool, want string, env ...string) {
		dir := GinkgoT().TempDir()
		lib, err := os.ReadFile("lib.sh")
		Expect(err).NotTo(HaveOccurred())
		script, err := os.ReadFile("down.sh")
		Expect(err).NotTo(HaveOccurred())
		for name, body := range map[string]string{
			// The host may run a cluster of the name, whose disk is not the spec's.
			"lib.sh": string(lib) + "\nosd_image() { :; }\nremove_disk() { :; }\n", "down.sh": string(script),
			"rgw-go-down.sh": "#!/bin/bash\n", "rooket": "#!/bin/bash\necho \"$ROOKET_NAME $*\"\n",
		} {
			Expect(os.WriteFile(filepath.Join(dir, name), []byte(body), 0o700)).To(Succeed()) //nolint:gosec // scripts the spec runs
		}
		out := filepath.Join(dir, "out", "shared", "squid")
		Expect(os.MkdirAll(out, 0o700)).To(Succeed())
		cmd := exec.CommandContext(ctx, filepath.Join(dir, "down.sh"), "squid") //nolint:gosec // the copied script
		cmd.Env = slices.Concat(os.Environ(), []string{"ROOKET=" + filepath.Join(dir, "rooket"), "RGW_GO_CLUSTER=shared"}, env)
		said, err := cmd.CombinedOutput()
		Expect(err == nil).To(Equal(!held), string(said))
		Expect(string(said)).To(ContainSubstring(want))
		_, err = os.Stat(out)
		Expect(err == nil).To(Equal(held))
	},
		Entry("not by hand", true, "make cluster-shared RELEASE=squid REPLACE=true"),
		Entry("for make cluster-shared", false, "rgw-go-squid-shared down --delete-disks", "RGW_GO_SHARED_DOWN=true"),
	)

	It("has nodes.sh list the containers of its cluster, those that stop too", func(ctx SpecContext) {
		engine := filepath.Join(GinkgoT().TempDir(), "engine")
		Expect(os.WriteFile(engine, []byte("#!/bin/bash\nprintf '%s\\n' \"$@\"\n"), 0o700)).To(Succeed()) //nolint:gosec // it must run
		stdout, stderr, err := runScript(ctx, append(os.Environ(), "ROOKET_ENGINE="+engine, "RGW_GO_CLUSTER=shared"), "nodes.sh", "squid")
		Expect(err).NotTo(HaveOccurred(), stderr)
		Expect(strings.Split(stdout, "\n")).To(ContainElements("ps", "--all", "label=io.x-k8s.kind.cluster=rgw-go-squid-shared"))
	})

	It("knows the cluster of an up.sh that failed, and keeps what out/ held", func(ctx SpecContext) {
		dir := GinkgoT().TempDir()
		values := filepath.Join("squid", "values", "rook-ceph-cluster.yaml")
		Expect(os.MkdirAll(filepath.Join(dir, filepath.Dir(values)), 0o700)).To(Succeed())
		for _, f := range []string{"lib.sh", "up.sh", values} {
			b, err := os.ReadFile(f)
			Expect(err).NotTo(HaveOccurred())
			Expect(os.WriteFile(filepath.Join(dir, f), b, 0o700)).To(Succeed()) //nolint:gosec // it must run
		}
		pid := filepath.Join(dir, "out", "squid", "rgw-go.pid")
		Expect(os.MkdirAll(filepath.Dir(pid), 0o700)).To(Succeed())
		Expect(os.WriteFile(pid, []byte("1\n"), 0o600)).To(Succeed())
		cmd := exec.CommandContext(ctx, filepath.Join(dir, "up.sh"), "squid") //nolint:gosec // the copied script
		cmd.Env = append(os.Environ(), "ROOKET=/bin/false", "RGW_GO_CLUSTER=c16")
		out, err := cmd.CombinedOutput()
		Expect(err).To(HaveOccurred())
		held, err := os.ReadFile(filepath.Join(dir, "out", "squid", "cluster")) //nolint:gosec // in the spec's directory
		Expect(err).NotTo(HaveOccurred(), string(out))
		Expect(string(held)).To(Equal("rgw-go-squid-c16\n"))
		Expect(pid).To(BeAnExistingFile(), "the rgw-go of a cluster already up is still known")
	})
})

// copyTree copies the scripts and values files under hack/rooket, and returns
// the copy's directory.
func copyTree(files ...string) string {
	GinkgoHelper()
	dir := GinkgoT().TempDir()
	for _, f := range files {
		b, err := os.ReadFile(filepath.Clean(f))
		Expect(err).NotTo(HaveOccurred())
		Expect(os.MkdirAll(filepath.Dir(filepath.Join(dir, f)), 0o700)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, f), b, 0o700)).To(Succeed()) //nolint:gosec // the scripts must run
	}
	return dir
}

// releaseFiles are what up.sh builds a release's cluster from.
func releaseFiles(release string) []string {
	GinkgoHelper()
	values, err := filepath.Glob(filepath.Join(release, "values", "*.yaml"))
	Expect(err).NotTo(HaveOccurred())
	Expect(values).NotTo(BeEmpty())
	return append(values, filepath.Join(release, "config.yaml"))
}

// pins is what pins.sh prints.
type pins struct {
	Cluster     string `json:"cluster"`
	Out         string `json:"out"`
	CephVersion string `json:"ceph_version"`
	Harness     string `json:"harness"`
}

// pinsOf runs the pins.sh of dir for a release's shared cluster.
func pinsOf(ctx context.Context, dir, release string) pins {
	GinkgoHelper()
	cmd := exec.CommandContext(ctx, filepath.Join(dir, "pins.sh"), release) //nolint:gosec // the copied script
	cmd.Env = append(os.Environ(), "RGW_GO_CLUSTER=shared")
	out, err := cmd.Output()
	Expect(err).NotTo(HaveOccurred())
	var p pins
	Expect(json.Unmarshal(out, &p)).To(Succeed())
	return p
}

var _ = Describe("pins.sh, which tells make check-cluster what the checkout pins", func() {
	for _, release := range []string{"squid", "tentacle"} {
		It("names "+release+"'s cluster, its client config and its Ceph version", func(ctx SpecContext) {
			dir := copyTree(append(releaseFiles(release), "lib.sh", "pins.sh")...)
			p := pinsOf(ctx, dir, release)
			Expect(p.Cluster).To(Equal("rgw-go-" + release + "-shared"))
			Expect(p.Out).To(Equal(filepath.Join(dir, "out", "shared", release)))
			Expect(p.CephVersion).To(Equal(libLines(ctx, `use_release "$1"; pinned_version`, release)[0]))
			Expect(p.Harness).To(MatchRegexp(`^[0-9a-f]{16}$`))
		})
	}

	It("gives two checkouts one digest until a value of the cluster's differs", func(ctx SpecContext) {
		files := append(releaseFiles("squid"), "lib.sh", "pins.sh")
		a, b := copyTree(files...), copyTree(files...)
		want := pinsOf(ctx, a, "squid").Harness
		Expect(pinsOf(ctx, b, "squid").Harness).To(Equal(want))
		for _, name := range releaseFiles("squid") {
			f, err := os.OpenFile(filepath.Join(b, filepath.Clean(name)), os.O_APPEND|os.O_WRONLY, 0)
			Expect(err).NotTo(HaveOccurred())
			_, err = f.WriteString("# changed\n")
			Expect(err).NotTo(HaveOccurred())
			Expect(f.Close()).To(Succeed())
			got := pinsOf(ctx, b, "squid").Harness
			Expect(got).NotTo(Equal(want), name)
			want = got
		}
	})
})

var _ = Describe("the OSD's disk, which RGW_GO_OSD_DISK places", func() {
	const setup = `export RGW_GO_CLUSTER=specdisk; use_release squid; RGW_GO_OSD_DISK=$1 RGW_GO_OSD_DISK_GB=$2 setup_disk`

	// rooket prints its arguments.
	BeforeEach(func() { GinkgoT().Setenv("ROOKET", "echo") })

	It("is made in the directory named, of the size named", func(ctx SpecContext) {
		dir := GinkgoT().TempDir()
		Expect(libLines(ctx, setup, dir, "1")).To(Equal([]string{
			"block setup --name rgw-go-squid-specdisk --workers 1 --disk-count 1 --disk-size 1 --data-dir " + dir + "/rgw-go-squid-specdisk",
		}))
	})

	It("is left to rooket when no place is named", func(ctx SpecContext) {
		Expect(libLines(ctx, setup, "", "6")).To(Equal([]string{""}))
	})

	DescribeTable("is refused", func(ctx SpecContext, disk, gb, want string) {
		if disk == "" {
			disk = GinkgoT().TempDir()
		}
		out, stderr, err := libRun(ctx, setup, disk, gb)
		Expect(err).To(HaveOccurred())
		Expect(stderr).To(ContainSubstring(want))
		Expect(out).To(BeEmpty())
	},
		Entry("a relative directory", "disks", "6", "RGW_GO_OSD_DISK is memory or an absolute directory, not 'disks'"),
		Entry("a size that is no number", "", "6G", "RGW_GO_OSD_DISK_GB is a number of GiB, not '6G'"),
		Entry("a size the place has no room for", "", "9999999", "and the OSD's disk may grow to 9999999"),
	)

	// What another user of the host may have put at the name first. Each
	// plants it and returns what must outlive the refusal.
	elsewhere := func() string {
		file := filepath.Join(GinkgoT().TempDir(), "worker0-disk0.img")
		Expect(os.WriteFile(file, []byte("theirs"), 0o600)).To(Succeed())
		return file
	}
	plantedDir := func(mode os.FileMode) func(string) string {
		return func(dir string) string {
			Expect(os.Mkdir(dir, 0o700)).To(Succeed())
			file := filepath.Join(dir, "worker0-disk0.img")
			Expect(os.WriteFile(file, []byte("theirs"), 0o600)).To(Succeed())
			Expect(os.Chmod(dir, mode)).To(Succeed())
			return file
		}
	}
	linkedDir := func(dir string) string {
		file := elsewhere()
		Expect(os.Chmod(filepath.Dir(file), 0o700)).To(Succeed()) //nolint:gosec // as private as the real one
		Expect(os.Symlink(filepath.Dir(file), dir)).To(Succeed())
		return file
	}
	linkedImage := func(dir string) string {
		file := elsewhere()
		Expect(os.Mkdir(dir, 0o700)).To(Succeed())
		Expect(os.Symlink(file, filepath.Join(dir, "worker0-disk0.img"))).To(Succeed())
		return file
	}
	imageDir := func(dir string) string {
		file := filepath.Join(dir, "worker0-disk0.img")
		Expect(os.MkdirAll(file, 0o700)).To(Succeed())
		return file
	}
	const (
		notDir   = "is not a directory of yours that is closed to everybody else"
		notImage = "is not a plain file of yours"
	)

	DescribeTable("refuses what another user may have planted, to start on and to take down",
		func(ctx SpecContext, plant func(dir string) string, user, want string) {
			disks := GinkgoT().TempDir()
			dir := filepath.Join(disks, "rgw-go-squid-specdisk")
			file := plant(dir)
			for body, arg := range map[string]string{
				setup: disks,
				`export RGW_GO_CLUSTER=specdisk; use_release squid; remove_disk "$1"`: filepath.Join(dir, "worker0-disk0.img"),
			} {
				out, stderr, err := libRun(ctx, user+body, arg, "1")
				Expect(err).To(HaveOccurred(), body)
				Expect(stderr).To(And(ContainSubstring(dir), ContainSubstring(want)), body)
				Expect(out).To(BeEmpty(), "rooket was not called")
				_, err = os.Lstat(file)
				Expect(err).NotTo(HaveOccurred(), "what was planted is left as it was")
			}
		},
		Entry("a link to a directory", linkedDir, "", notDir),
		Entry("a directory others can enter", plantedDir(0o711), "", notDir),
		Entry("another user's directory", plantedDir(0o700), "id() { echo 4242; }; ", notDir),
		Entry("a link for the image", linkedImage, "", notImage),
		Entry("a directory for the image", imageDir, "", notImage),
	)

	It("starts on a directory and an image that are the user's own", func(ctx SpecContext) {
		disks := GinkgoT().TempDir()
		plantedDir(0o700)(filepath.Join(disks, "rgw-go-squid-specdisk"))
		Expect(libLines(ctx, setup, disks, "1")).To(HaveExactElements(HavePrefix("block setup ")))
	})

	It("takes an image of root's, and none of a third user's", func(ctx SpecContext) {
		libLines(ctx, `own_image /etc/passwd`)
		image := elsewhere()
		_, stderr, err := libRun(ctx, `id() { echo 4242; }; own_image "$1"`, image)
		Expect(err).To(HaveOccurred())
		Expect(stderr).To(ContainSubstring(image + " " + notImage))
	})

	It("makes its directory closed to everybody else", func(ctx SpecContext) {
		disks := GinkgoT().TempDir()
		libLines(ctx, setup, disks, "1")
		made, err := os.Stat(filepath.Join(disks, "rgw-go-squid-specdisk"))
		Expect(err).NotTo(HaveOccurred())
		Expect(made.Mode()).To(Equal(os.ModeDir | 0o700))
	})

	It("stays while the kernel exports it", func(ctx SpecContext) {
		image := filepath.Join(GinkgoT().TempDir(), "rgw-go-squid-specdisk", "worker0-disk0.img")
		Expect(os.Mkdir(filepath.Dir(image), 0o700)).To(Succeed())
		Expect(os.WriteFile(image, nil, 0o600)).To(Succeed())
		_, stderr, err := libRun(ctx, `export RGW_GO_CLUSTER=specdisk; use_release squid; osd_image() { echo it; }; remove_disk "$1"`, image)
		Expect(err).To(HaveOccurred())
		Expect(stderr).To(ContainSubstring("the kernel still exports " + image))
		Expect(image).To(BeAnExistingFile())
	})

	It("goes with its directory when the cluster does, and is no error when rooket removed it", func(ctx SpecContext) {
		image := filepath.Join(GinkgoT().TempDir(), "rgw-go-squid-specdisk", "worker0-disk0.img")
		Expect(os.Mkdir(filepath.Dir(image), 0o700)).To(Succeed())
		Expect(os.WriteFile(image, nil, 0o600)).To(Succeed())
		for range 2 {
			libLines(ctx, `export RGW_GO_CLUSTER=specdisk; use_release squid; remove_disk "$1"`, image)
			Expect(filepath.Dir(image)).NotTo(BeADirectory())
		}
	})
})

var _ = Describe("attach.sh", func() {
	It("fails when no cluster answers, and keeps the client config it found", func(ctx SpecContext) {
		dir := copyTree(append(releaseFiles("squid"), "lib.sh", "attach.sh")...)
		conf := filepath.Join(dir, "out", "shared", "squid", "ceph.conf")
		Expect(os.MkdirAll(filepath.Dir(conf), 0o700)).To(Succeed())
		Expect(os.WriteFile(conf, []byte("[global]\n"), 0o600)).To(Succeed())
		cmd := exec.CommandContext(ctx, filepath.Join(dir, "attach.sh"), "squid") //nolint:gosec // the copied script
		cmd.Env = append(os.Environ(), "ROOKET=/bin/false", "RGW_GO_CLUSTER=shared")
		out, err := cmd.CombinedOutput()
		Expect(err).To(HaveOccurred())
		Expect(string(out)).To(ContainSubstring("rooket cannot list the clusters"))
		Expect(cmd.ProcessState.ExitCode()).To(Equal(1))
		Expect(conf).To(BeAnExistingFile())
	})

	DescribeTable("tells no such cluster, which may be started, from one that does not answer",
		func(ctx SpecContext, listed string, status int, message string) {
			dir := copyTree(append(releaseFiles("squid"), "lib.sh", "attach.sh")...)
			rooket := filepath.Join(dir, "rooket")
			list := "NAME LIVE REGISTRY-PORT STATE-DIR\nrgw-go-squid podman 5001 /x\n" + listed
			Expect(os.WriteFile(rooket, []byte("#!/bin/sh\n[ \"$1\" = list ] && printf '"+list+"'\n"), 0o700)).To(Succeed()) //nolint:gosec // a script the spec runs
			cmd := exec.CommandContext(ctx, filepath.Join(dir, "attach.sh"), "squid")                                        //nolint:gosec // the copied script
			cmd.Env = append(os.Environ(), "ROOKET="+rooket, "RGW_GO_CLUSTER=shared")
			out, err := cmd.CombinedOutput()
			Expect(err).To(HaveOccurred())
			Expect(cmd.ProcessState.ExitCode()).To(Equal(status), string(out))
			Expect(string(out)).To(ContainSubstring(message))
		},
		Entry("none, beside another cluster of the release", "", 3, "there is no cluster rgw-go-squid-shared"),
		Entry("one that runs", "rgw-go-squid-shared podman 5002 /y\n", 1, "the cluster rgw-go-squid-shared does not answer"),
		Entry("one whose nodes are gone", "rgw-go-squid-shared - 5002 /y\n", 1, "the cluster rgw-go-squid-shared does not answer"),
	)
})

var _ = Describe("entity_options, the parity options rgw-go-up.sh sets on each gateway's entity", func() {
	var parity []string

	BeforeEach(func(ctx SpecContext) {
		parity = libLines(ctx, `printf '%s\n' "${parity_options[@]}"`)
		Expect(parity).To(ContainElements("rgw_enable_lc_threads=false", "rgw_lc_debug_interval=10"))
	})

	DescribeTable("gives rgw-go every parity option, rgw_enable_lc_threads as the LC mode passes it",
		func(ctx SpecContext, lc string) {
			want := slices.Clone(parity)
			want[slices.Index(want, "rgw_enable_lc_threads=false")] = "rgw_enable_lc_threads=" + lc
			Expect(libLines(ctx, `entity_options rgw-go "$1"`, lc)).To(Equal(want))
		},
		Entry("off, as the parity options have it", "false"),
		Entry("on, for a mode that runs rgw-go's worker", "true"),
	)

	It("gives radosgw every parity option but rgw_enable_lc_threads, which its object store's rgwConfig holds",
		func(ctx SpecContext) {
			want := slices.DeleteFunc(slices.Clone(parity), func(kv string) bool {
				return strings.HasPrefix(kv, "rgw_enable_lc_threads=")
			})
			Expect(libLines(ctx, `entity_options radosgw`)).To(Equal(want))
		})

	It("is what rgw-go-up.sh converges each entity to, on lines the script runs", func() {
		data, err := os.ReadFile("rgw-go-up.sh")
		Expect(err).NotTo(HaveOccurred())
		Expect(string(data)).To(SatisfyAll(
			MatchRegexp(`(?m)^mapfile -t rgw_go_options < <\(entity_options rgw-go "\$\{lc_threads\}"\)$`),
			MatchRegexp(`(?m)^mapfile -t radosgw_options < <\(entity_options radosgw\)$`),
			MatchRegexp(`(?m)^converge "\$\{rgw_go_entity\}" "\$\{rgw_go_options\[@\]\}"$`),
			MatchRegexp(`(?m)^converge "\$\{radosgw_entity\}" "\$\{radosgw_options\[@\]\}"$`),
		))
	})
})

var _ = Describe("rgw-go's serve flags, which make lc-mode restarts it with", func() {
	It("rgw-go-up.sh records the serve flags it starts rgw-go with, one a line, on a line it runs", func() {
		data, err := os.ReadFile("rgw-go-up.sh")
		Expect(err).NotTo(HaveOccurred())
		Expect(string(data)).To(MatchRegexp(
			`(?m)^if \(\(\$#\)\); then printf '%s\\n' "\$@" >"\$\{flagsfile\}"; else : >"\$\{flagsfile\}"; fi\n` +
				`pid=\$\(RGW_GO_SERVICE_MAP=false "\$\{here\}/rgw-go-start.sh" "\$\{release\}" "\$\{log\}" serve "--metrics-addr=127.0.0.1:\$\{metrics_port\}" "\$@"`))
	})

	It("rgw-go-down.sh removes the serve flags with the pid", func(ctx SpecContext) {
		script, _, exited := downTree(ctx, serving)
		flags := filepath.Join(filepath.Dir(script), "out", "squid", "rgw-go.flags")
		Expect(os.WriteFile(flags, []byte("--rados-completions=pipe\n"), 0o600)).To(Succeed())
		ok, stdout, stderr := runDown(ctx, script)
		Expect(ok).To(BeTrue(), stdout+stderr)
		Expect(flags).NotTo(BeAnExistingFile())
		Eventually(exited).WithTimeout(5 * time.Second).WithPolling(10 * time.Millisecond).Should(Receive())
	})
})

// serveEngine stands in for podman or docker: it answers info as a rootful
// engine and inspect with pid 4242, and for a run writes to $FAKE_LOG the
// RGW_GO_SERVICE_MAP and RGW_GO_LOG_FORMAT a container it ran would take,
// as each -e NAME takes the engine's own value, then its arguments, one a
// line.
const serveEngine = `#!/usr/bin/env bash
case "$1" in
info) echo false ;;
run)
	{
		echo "RGW_GO_SERVICE_MAP=${RGW_GO_SERVICE_MAP-unset}" "RGW_GO_LOG_FORMAT=${RGW_GO_LOG_FORMAT-unset}"
		printf '%s\n' "$@"
	} >"${FAKE_LOG}"
	echo c0ffee
	;;
inspect) echo 4242 ;;
esac
`

var _ = Describe("rgw-go-up.sh's serve line, through which every rgw-go the scripts start goes", func() {
	It("starts rgw-go out of the manager's service map beside RGW_GO_LOG_FORMAT=json, over an inherited true", func(ctx SpecContext) {
		data, err := os.ReadFile("rgw-go-up.sh")
		Expect(err).NotTo(HaveOccurred())
		line := regexp.MustCompile(`(?ms)^pid=\$\(.*?"\)$`).FindString(string(data))
		Expect(line).To(ContainSubstring("rgw-go-start.sh"), "rgw-go-up.sh's serve line")
		here, err := filepath.Abs(".")
		Expect(err).NotTo(HaveOccurred())
		dir := GinkgoT().TempDir()
		engine, fakeLog := filepath.Join(dir, "engine"), filepath.Join(dir, "run")
		Expect(os.WriteFile(engine, []byte(serveEngine), 0o700)).To(Succeed())

		cmd := exec.CommandContext(ctx, "bash", "-c", `set -euo pipefail
here=$1 release=squid log=$2/rgw-go.log metrics_port=9481 port=7481 keyring=k conf=c realm=r zonegroup=g zone=z
set -- --rados-completions=pipe
`+line+`
echo "${pid}"`, "spec", here, dir)
		cmd.Env = []string{
			"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "RGW_GO_ENGINE=" + engine, "FAKE_LOG=" + fakeLog,
			"RGW_GO_IMAGE=ghcr.io/jhoblitt/rgw-go:local-v19.2.7", "RGW_GO_SERVICE_MAP=true",
		}
		var errOut strings.Builder
		cmd.Stderr = &errOut
		out, err := cmd.Output()
		Expect(err).NotTo(HaveOccurred(), errOut.String())
		Expect(string(out)).To(Equal("4242\n"))
		run, err := os.ReadFile(fakeLog)
		Expect(err).NotTo(HaveOccurred())
		lines := strings.Split(strings.TrimSuffix(string(run), "\n"), "\n")
		Expect(lines[0]).To(Equal("RGW_GO_SERVICE_MAP=false RGW_GO_LOG_FORMAT=json"))
		Expect(strings.Join(lines[1:], "\n")).To(SatisfyAll(
			ContainSubstring("-e\nRGW_GO_SERVICE_MAP\n"), ContainSubstring("-e\nRGW_GO_LOG_FORMAT\n"),
			HaveSuffix("\nserve\n--metrics-addr=127.0.0.1:9481\n--rados-completions=pipe\n--\n--id\nrgw.rgw-go\n"+
				"--keyring\nk\n-c\nc\n--rgw-realm=r\n--rgw-zonegroup=g\n--rgw-zone=z\n--rgw-frontends=beast endpoint=127.0.0.1:7481"),
		))
	})
})

// mapStubs, run once lib.sh is sourced, answer ceph_cmd's service dump with
// the file $1, and make sleep advance bash's SECONDS rather than wait, so
// that wait_rgw's 180 s pass at once.
const mapStubs = `dump=$1
ceph_cmd() { [[ "$*" == "service dump -f json" ]] && cat "${dump}"; }
sleep() { SECONDS=$((SECONDS + $1)); }
`

// radosgwEntry is the service map entry of Rook's radosgw under gid: Rook
// sets POD_NAME on it, which librados reports as pod_name.
func radosgwEntry(gid int) string {
	return podEntry(gid, "rook-ceph-rgw-ceph-objectstore-a-568b7fb698-z74ft")
}

// podEntry is radosgwEntry run with POD_NAME set to pod, which librados
// reports as pod_name whenever it is set, empty or not.
func podEntry(gid int, pod string) string {
	return fmt.Sprintf(`{"gid": %d, "start_stamp": "2026-11-14T12:00:00.000000+0000", "metadata": {
	  "id": "ceph.objectstore.a", "pod_name": %q,
	  "pod_namespace": "rook-ceph", "realm_name": "ceph-objectstore", "zonegroup_name": "ceph-objectstore",
	  "zone_name": "ceph-objectstore", "frontend_config#0": "beast port=80"}}`, gid, pod)
}

// rgwGoEntry is the service map entry, under gid, of an rgw-go the harness
// runs on the host as client.rgw.<id> or client.<id>: no pod sets its
// POD_NAME, so librados reports no pod_name.
func rgwGoEntry(gid int, id string) string {
	return fmt.Sprintf(`{"gid": %d, "start_stamp": "2026-11-14T12:05:00.000000+0000", "metadata": {
	  "id": %q, "realm_name": "ceph-objectstore", "zonegroup_name": "ceph-objectstore",
	  "zone_name": "ceph-objectstore", "frontend_config#0": "beast endpoint=127.0.0.1:7481"}}`, gid, id)
}

// serviceDump writes ceph service dump -f json's output listing entries
// under their gids, and returns its path.
func serviceDump(entries ...string) string {
	GinkgoHelper()
	daemons := map[string]json.RawMessage{"summary": json.RawMessage(`""`)}
	for _, e := range entries {
		var d struct {
			GID int64 `json:"gid"`
		}
		Expect(json.Unmarshal([]byte(e), &d)).To(Succeed())
		daemons[strconv.FormatInt(d.GID, 10)] = json.RawMessage(e)
	}
	data, err := json.Marshal(map[string]any{"services": map[string]any{"rgw": map[string]any{"daemons": daemons}}})
	Expect(err).NotTo(HaveOccurred())
	path := filepath.Join(GinkgoT().TempDir(), "service-dump.json")
	Expect(os.WriteFile(path, data, 0o600)).To(Succeed())
	return path
}

var _ = Describe("the radosgw entries wait_rgw reads, which skip every rgw-go's", func() {
	It("rgw_daemon prints the radosgw's entry from a map listing rgw-gos on either side of it", func(ctx SpecContext) {
		dump := serviceDump(rgwGoEntry(4100, "rgw-go"), radosgwEntry(4721), rgwGoEntry(4722, "admin"))
		Expect(libLines(ctx, mapStubs+`rgw_daemon`, dump)).To(HaveExactElements(MatchJSON(radosgwEntry(4721))))
	})

	It("wait_rgw keeps an entry whose pod_name is empty beside one whose pod_name is set", func(ctx SpecContext) {
		dump := serviceDump(radosgwEntry(4100), rgwGoEntry(4721, "rgw-go"), podEntry(4800, ""))
		Expect(libLines(ctx, mapStubs+`wait_rgw spec spec 'length > 0'`, dump)).To(HaveExactElements(
			MatchJSON("[" + radosgwEntry(4100) + ", " + podEntry(4800, "") + "]")))
	})

	Context("in populate.sh's wait for the radosgw's reload", func() {
		var waitReload string

		BeforeEach(func() {
			data, err := os.ReadFile("populate.sh")
			Expect(err).NotTo(HaveOccurred())
			waitReload = regexp.MustCompile(`(?ms)^wait_reload\(\) \{$.*?^\}$`).FindString(string(data))
			Expect(waitReload).To(ContainSubstring("wait_rgw "), "populate.sh's wait_reload")
		})

		// reload runs populate.sh's wait_reload after a use_site that read
		// the radosgw under gid 4100, over the map dump lists.
		reload := func(ctx context.Context, dump string) (stderr string, err error) {
			_, stderr, err = libRun(ctx, mapStubs+`ROOKET_NAME=rgw-go-squid; rgw='{"gid": 4100}'; eval "$2"; wait_reload`,
				dump, waitReload)
			return stderr, err
		}

		It("goes on waiting while only rgw-gos have new gids, and leaves them out of its message", func(ctx SpecContext) {
			var listed bytes.Buffer
			Expect(json.Compact(&listed, []byte(radosgwEntry(4100)))).To(Succeed())
			stderr, err := reload(ctx, serviceDump(radosgwEntry(4100), rgwGoEntry(4721, "rgw-go"), rgwGoEntry(4722, "admin")))
			Expect(err).To(HaveOccurred())
			Expect(stderr).To(HavePrefix("spec: the radosgw did not finish reloading the committed period in 180s " +
				"(radosgw entries: [" + listed.String() + "]); restart it with "))
		})

		It("ends once the radosgw has a new gid, its old one still listed beside an rgw-go", func(ctx SpecContext) {
			stderr, err := reload(ctx, serviceDump(radosgwEntry(4100), radosgwEntry(4800), rgwGoEntry(4721, "rgw-go")))
			Expect(err).NotTo(HaveOccurred(), stderr)
		})
	})
})
