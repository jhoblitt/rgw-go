package rgwpause_test

import (
	"debug/elf"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// leftAlone names what radosgw imports from the classes that carry a request
// and the library does not stand before.
var leftAlone = map[string]string{
	"IoCtx":                               "made, copied and destroyed",
	"IoCtx::application_enable":           "a monitor command",
	"IoCtx::aio_unwatch":                  "a watch",
	"IoCtx::aio_watch":                    "a watch",
	"IoCtx::aio_watch2":                   "a watch",
	"IoCtx::cct":                          "sends nothing",
	"IoCtx::close":                        "sends nothing",
	"IoCtx::decode_notify_response":       "sends nothing",
	"IoCtx::dup":                          "sends nothing",
	"IoCtx::get_id":                       "sends nothing",
	"IoCtx::get_instance_id":              "sends nothing",
	"IoCtx::get_last_version":             "sends nothing",
	"IoCtx::get_pool_name":                "sends nothing",
	"IoCtx::is_valid":                     "sends nothing",
	"IoCtx::locator_set_key":              "sends nothing",
	"IoCtx::nobjects_begin":               "lists a pool; returns a class by value, which the library's one signature cannot pass on",
	"IoCtx::nobjects_end":                 "sends nothing",
	"IoCtx::notify_ack":                   "answers a notify",
	"IoCtx::pool_required_alignment2":     "sends nothing",
	"IoCtx::pool_requires_alignment2":     "sends nothing",
	"IoCtx::set_namespace":                "sends nothing",
	"IoCtx::set_pool_full_try":            "sends nothing",
	"IoCtx::unwatch2":                     "a watch",
	"IoCtx::watch2":                       "a watch",
	"ObjectOperation::set_op_flags2":      "flags of the step before it",
	"ObjectOperation::size":               "sends nothing",
	"Objecter":                            "made",
	"Objecter::_get_latest_version":       "asks the monitors",
	"Objecter::allocate_selfmanaged_snap": "a snapshot",
	"Objecter::create_pool":               "a pool",
	"Objecter::create_pool_snap":          "a snapshot",
	"Objecter::delete_pool":               "a pool",
	"Objecter::delete_pool_snap":          "a snapshot",
	"Objecter::delete_selfmanaged_snap":   "a snapshot",
	"Objecter::enumerate_objects":         "lists a pool",
	"Objecter::get_fs_stats_":             "asks the monitors",
	"Objecter::get_pool_stats_":           "asks the monitors",
	"Objecter::init":                      "sends nothing",
	"Objecter::linger_by_cookie":          "a watch",
	"Objecter::linger_cancel":             "a watch",
	"Objecter::linger_check":              "a watch",
	"Objecter::linger_notify":             "a notify of neorados",
	"Objecter::linger_register":           "a watch",
	"Objecter::linger_watch":              "a watch",
	"Objecter::shutdown":                  "sends nothing",
	"Objecter::start":                     "sends nothing",
	"Objecter::submit_command":            "a command to an OSD",
	"Objecter::subsystem_cancel":          "sends nothing",
	"rados_aio_get_return_value":          "sends nothing",
}

// objecter is the function that every request to an object goes through in the
// end, neorados's too, which goes past librados.
const objecter = "_ZN8Objecter9op_submitEPNS_2OpEPmPi"

// quietObjecters are the versions of radosgw that carry an Objecter of their
// own and in whose binary nothing sends through neorados: neorados's
// RADOS::execute_ has no caller in its disassembly.
var quietObjecters = []string{"19.2.7"}

// function is the class and name of a mangled function of librados or of the
// Objecter, "IoCtx::operate", without its arguments; a constructor's,
// destructor's or operator's is its class alone. It is empty for any other
// symbol, and for a class that carries no object request.
func function(symbol string) string {
	if strings.HasPrefix(symbol, "rados_") {
		return symbol
	}
	rest, ok := strings.CutPrefix(symbol, "_ZN")
	if !ok {
		return ""
	}
	rest = strings.TrimPrefix(rest, "K")
	var names []string
	for {
		digits := len(rest) - len(strings.TrimLeft(rest, "0123456789"))
		n, err := strconv.Atoi(rest[:digits])
		if err != nil || len(rest) < digits+n {
			break
		}
		names = append(names, rest[digits:digits+n])
		rest = rest[digits+n:]
	}
	if len(names) > 2 && names[0] == "librados" {
		names = names[2:] // librados::v14_2_0
	}
	if len(names) == 0 {
		return ""
	}
	switch names[0] {
	case "IoCtx", "ObjectOperation", "ObjectReadOperation", "ObjectWriteOperation", "Objecter":
		return strings.Join(names, "::")
	}
	return ""
}

var _ = Describe("the pause library", func() {
	var (
		radosgw, lib string
		imported     []string // what radosgw imports that carries a request, mangled
		exported     map[string]bool
		own          bool // radosgw carries an Objecter, and does not import one
	)

	BeforeEach(func(ctx SpecContext) {
		needBuilder()
		var err error
		radosgw, err = exec.LookPath("radosgw")
		Expect(err).NotTo(HaveOccurred())
		lib = build(ctx)

		imported, exported = nil, map[string]bool{}
		file, err := elf.Open(radosgw)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(file.Close)
		symbols, err := file.ImportedSymbols()
		Expect(err).NotTo(HaveOccurred())
		for _, s := range symbols {
			if function(s.Name) != "" {
				imported = append(imported, s.Name)
			}
		}
		Expect(imported).NotTo(BeEmpty(), "%s imports nothing of librados", radosgw)
		all, err := file.DynamicSymbols()
		Expect(err).NotTo(HaveOccurred())
		own = slices.ContainsFunc(all, func(s elf.Symbol) bool { return s.Name == objecter && s.Section != elf.SHN_UNDEF })

		preload, err := elf.Open(lib)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(preload.Close)
		dynamic, err := preload.DynamicSymbols()
		Expect(err).NotTo(HaveOccurred())
		for _, s := range dynamic {
			if s.Section != elf.SHN_UNDEF {
				exported[s.Name] = true
			}
		}
	})

	// The next two see what radosgw imports. A request it sends through a
	// library linked into it goes past them, and past the pause library.
	It("knows every form of a request the release's radosgw imports", func() {
		var unknown []string
		for _, symbol := range imported {
			if !exported[symbol] && leftAlone[function(symbol)] == "" {
				unknown = append(unknown, function(symbol)+" "+symbol)
			}
		}
		Expect(unknown).To(BeEmpty(), "wrap each in preload/pause.c, or say in leftAlone why not")
	})

	It("is not passed by an Objecter that radosgw carries itself, as far as somebody has looked", func() {
		if !own {
			Expect(imported).To(ContainElement(objecter), "how radosgw sends past librados")
			return
		}
		Expect(quietObjecters).To(ContainElement(os.Getenv("RGW_GO_TEST_CEPH_VERSION")),
			"what this radosgw sends through its own Objecter is neither heard nor held: look for a caller of neorados's RADOS::execute_ "+
				"in its disassembly, and add the version to quietObjecters if there is none")
	})

	It("stands before each form it wraps in the release's radosgw", func(ctx SpecContext) {
		out := filepath.Join(GinkgoT().TempDir(), "bindings")
		cmd := exec.CommandContext(ctx, radosgw, "--version")
		cmd.Env = append(os.Environ(), "LD_PRELOAD="+lib, "LD_BIND_NOW=1", "LD_DEBUG=bindings", "LD_DEBUG_OUTPUT="+out)
		version, err := cmd.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), "%s", version)
		Expect(string(version)).To(ContainSubstring("ceph version " + os.Getenv("RGW_GO_TEST_CEPH_VERSION") + " "))

		logs, err := filepath.Glob(out + ".*")
		Expect(err).NotTo(HaveOccurred())
		Expect(logs).To(HaveLen(1))
		bindings, err := os.ReadFile(logs[0])
		Expect(err).NotTo(HaveOccurred())
		line := regexp.MustCompile("binding file " + regexp.QuoteMeta(radosgw) + ` \[0\] to ` + regexp.QuoteMeta(lib) + ` \[0\]: normal symbol .([^']+)'`)
		var bound []string
		for _, m := range line.FindAllSubmatch(bindings, -1) {
			if function(string(m[1])) != "" {
				bound = append(bound, string(m[1]))
			}
		}

		var want []string
		for _, symbol := range imported {
			if exported[symbol] {
				want = append(want, symbol)
			}
		}
		Expect(bound).To(ConsistOf(want))
		AddReportEntry("forms bound", len(bound), ReportEntryVisibilityAlways)
	})
})
