package gateway_test

import (
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/hack/bench/gateway/internal/gateway"
)

var _ = Describe("a profile's steps", func() {
	var h *host

	BeforeEach(func() { h = newHost() })

	// The goldens are the commands that the comparison's shell script ran
	// before this command replaced it, traced for the first six profiles, and
	// those of the profiles added since; space is a wait for the dataset's
	// room, and collect a collection of the garbage.
	DescribeTable("are the traced commands in their order",
		func(gw string, s gateway.Settings, want string) {
			st := h.state(h.config(gw, s))
			var got strings.Builder
			for _, p := range gateway.Profiles {
				got.WriteString("# " + p + "\n")
				for _, step := range st.Steps(p) {
					if step.Cmd == nil {
						got.WriteString(step.What + "\n")
						continue
					}
					got.WriteString(h.line(st, *step.Cmd) + "\n")
				}
			}
			Expect(got.String()).To(Equal(golden(want)))
		},
		Entry("against radosgw", "radosgw", gateway.Settings{}, "profiles.txt"),
		Entry("against rgw-go, BENCH_SMOKE=1", "rgw-go", gateway.Settings{Smoke: "1"}, "profiles-smoke.txt"),
	)

	It("measure the phases and nothing else, and have rgw-go profiled through the last", func() {
		st := h.state(h.config("rgw-go", gateway.Settings{Conc: "8 1"}))
		for _, p := range gateway.Profiles {
			var measured, last []int
			for i, s := range st.Steps(p) {
				if s.Cmd == nil {
					continue
				}
				bounded := slices.ContainsFunc(s.Cmd.Args, func(a string) bool { return a == "--jsonfile" || a == "-duration" })
				Expect(s.Measured).To(Equal(bounded), "%s: %s", p, s.Cmd)
				if s.Measured {
					measured = append(measured, i)
				}
				if s.Last {
					last = append(last, i)
				}
			}
			Expect(measured).NotTo(BeEmpty(), p)
			Expect(last).To(Equal(measured[len(measured)-1:]), p)
		}
	})

	It("give every tool the secret in its environment, and never in its arguments", func() {
		st := h.state(h.config("radosgw", gateway.Settings{}))
		for _, p := range gateway.Profiles {
			for _, s := range st.Steps(p) {
				if s.Cmd == nil || strings.HasSuffix(s.Cmd.Name, "/httpload") {
					continue
				}
				Expect(s.Cmd.Env).To(ConsistOf("AWS_SECRET_ACCESS_KEY=bench-secret-0123456789abcdefghijklmnopqrstuv"), p)
				Expect(s.Cmd.String()+s.What).NotTo(ContainSubstring("bench-secret"), p)
			}
		}
	})

	It("share small-put's keys among ver-put's phases, which keep every version", func() {
		st := h.state(h.config("radosgw", gateway.Settings{Seconds: "5", Conc: "1 8"}))
		var phases []string
		for _, s := range st.Steps("ver-put") {
			if s.Measured {
				phases = append(phases, s.What)
			}
		}
		Expect(phases).To(Equal([]string{
			"elbencho -w -t 1 -n 0 -N 2666 -s 4k -b 4k --timelimit 5 bench-ver",
			"elbencho -w -t 8 -n 0 -N 2666 -s 4k -b 4k --timelimit 5 bench-ver",
		}))
	})
})

var _ = Describe("the run's other commands", func() {
	var h *host

	BeforeEach(func() { h = newHost() })

	DescribeTable("build the load generators its profiles need",
		func(profiles []string, want ...string) {
			st := h.state(h.config("radosgw", gateway.Settings{Profiles: profiles}))
			var got []string
			for _, c := range st.Builds() {
				got = append(got, h.line(st, c))
			}
			Expect(got).To(HaveExactElements(want))
		},
		Entry("small-put, none", []string{"small-put", "large-get", "list"}),
		Entry("noop, httpload", []string{"noop"}, "go -C REPO build -o REPO/hack/bench/out/httpload ./hack/bench/httpload"),
		Entry("comp-small-put, s3send", []string{"comp-small-put"}, "go -C REPO build -o REPO/hack/bench/out/s3send ./hack/bench/s3send"),
		Entry("comp-large-get, s3send", []string{"comp-large-get"}, "go -C REPO build -o REPO/hack/bench/out/s3send ./hack/bench/s3send"),
		Entry("crc-put, s3send", []string{"crc-put"}, "go -C REPO build -o REPO/hack/bench/out/s3send ./hack/bench/s3send"),
		Entry("ver-get, whose versioning s3send enables", []string{"ver-get"}, "go -C REPO build -o REPO/hack/bench/out/s3send ./hack/bench/s3send"),
	)

	It("restart rgw-go with its flags, stop it, remove the user and render the report", func() {
		st := h.state(h.config("rgw-go", gateway.Settings{RgwGoFlags: "--rados-completions=pipe --log-level=debug"}))
		build, up := st.RgwGoCmds()
		Expect(h.line(st, build)).To(Equal("go -C REPO build -tags=ceph_preview -o bin/rgw-go ./cmd/rgw-go"))
		Expect(h.line(st, up)).To(Equal("GODEBUG=gctrace=1 GO_TAGS=ceph_preview ROOKET=REPO/no-rooket REPO/hack/rooket/rgw-go-up.sh " +
			"tentacle --rados-completions=pipe --log-level=debug"))
		Expect(h.line(st, st.RgwGoDown())).To(Equal("ROOKET=REPO/no-rooket REPO/hack/rooket/rgw-go-down.sh tentacle"))
		Expect(h.line(st, st.RemoveUser())).To(Equal("ROOKET=REPO/no-rooket REPO/hack/admin/remove-user.sh tentacle bench"))
		Expect(h.line(st, st.Report())).To(Equal("go -C REPO run -tags=ceph_preview ./hack/bench/report gateway --dir DIR"))
	})

	It("delete the plain buckets' objects through the radosgw, whichever gateway is compared", func() {
		st := h.state(h.config("rgw-go", gateway.Settings{}))
		Expect(h.line(st, st.DeleteObjects("bench-small", "bench-list"))).To(Equal(
			"AWS_SECRET_ACCESS_KEY=bench-secret-0123456789abcdefghijklmnopqrstuv REPO/hack/bench/out/elbencho " +
				"--s3endpoints http://10.89.0.34:80 --s3key BENCH0000000000000AK --s3region ceph-objectstore --s3nocompress " +
				"--s3reqtimeout 30000 --nolive --s3multidel 1000 -t 2 bench-small bench-list"))
	})
})
