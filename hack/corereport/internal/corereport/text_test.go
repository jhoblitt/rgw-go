package corereport_test

import (
	"os"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/hack/corereport/internal/corereport"
)

func recorded(name string) string {
	GinkgoHelper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	Expect(err).NotTo(HaveOccurred())
	return string(data)
}

var _ = Describe("the files a core had mapped", func() {
	It("are the note's, the program first, each once", func() {
		files := corereport.MappedFiles(recorded("notes.txt"))
		Expect(files[0]).To(Equal("/usr/bin/python3.14"))
		Expect(files).To(ContainElements("/usr/lib64/librados.so.2.0.0", "/usr/lib64/ceph/libceph-common.so.2"))
		seen := map[string]bool{}
		for _, f := range files {
			Expect(seen).NotTo(HaveKey(f))
			seen[f] = true
		}
	})

	It("are none for a core cut short of its notes", func() {
		Expect(corereport.MappedFiles("")).To(BeEmpty())
		Expect(corereport.MappedFiles("readelf: Error: Not an ELF file\n")).To(BeEmpty())
	})
})

var _ = Describe("the debuginfo", func() {
	DescribeTable("is that of the Ceph packages a core had loaded, at the image's build, from its release's repository",
		func(owners, version string) {
			source := func(pkg string) []string {
				return []string{
					"--repofrompath=ceph,https://download.ceph.com/rpm-" + version + "/el9/x86_64",
					"--setopt=ceph.gpgcheck=1", "--setopt=ceph.gpgkey=https://download.ceph.com/keys/release.asc",
					pkg + "-debuginfo-2:" + version + "-0.el9.x86_64",
				}
			}
			Expect(corereport.DebuginfoSources(recorded(owners))).To(Equal([][]string{source("librados2"), source("ceph-common")}))
		},
		Entry("squid", "squid-owners.txt", "19.2.7"),
		Entry("tentacle", "tentacle-owners.txt", "20.2.4"),
	)
})

var _ = Describe("gdb's output", func() {
	It("is asked for without a frame's arguments", func() {
		Expect(corereport.GDBArgs("/usr/bin/radosgw-admin", "/cores/core.0")).To(ContainElements(
			"set print frame-arguments presence", "set print entry-values no", "file /usr/bin/radosgw-admin", "core-file /cores/core.0"))
	})

	It("keeps the threads, the frames and the libraries, and never the command line", func() {
		out := recorded("gdb.txt")
		Expect(out).To(ContainSubstring("--secret-key MADEUPARG --seed=MADEUPSEED"))
		kept := corereport.Frames(out)
		Expect(kept).NotTo(ContainSubstring("MADEUP"))
		Expect(kept).NotTo(ContainSubstring("left out"))
		Expect(kept).To(And(
			ContainSubstring("Program terminated with signal SIGTRAP, Trace/breakpoint trap.\n"),
			ContainSubstring("Yes (*)     /usr/lib64/librados.so.2\n"),
			ContainSubstring("(*): Shared library is missing debugging information.\n"),
			ContainSubstring("\nThread 1 (Thread 0x"),
			ContainSubstring(" in std::condition_variable::wait(std::unique_lock<std::mutex>&) () from /usr/lib64/librados.so.2\n"),
			ContainSubstring(" in rados_aio_wait_for_complete () from /usr/lib64/librados.so.2\n")))
	})

	DescribeTable("of a frame",
		func(line string, kept bool) {
			if kept {
				Expect(corereport.Frames(line + "\n")).To(Equal(line + "\n"))
				return
			}
			Expect(corereport.Frames(line + "\n")).To(Equal("#3 (left out: it shows more than a name)\n"))
		},
		Entry("keeps one with debuginfo, its arguments' presence alone", "#3  0x00007f12 in librados::AioCompletionImpl::wait_for_complete (...) at /usr/src/debug/src/librados/AioCompletionImpl.h:63", true),
		Entry("keeps one of a cephx function", "#3  0x00007f12 in CephxSessionHandler::sign_message(Message*) () from /usr/lib64/ceph/libceph-common.so.2", true),
		Entry("keeps one of an operator", "#3  0x00007f12 in ceph::buffer::list::operator=(ceph::buffer::list const&) () from /usr/lib64/librados.so.2", true),
		Entry("keeps one of no name", "#3  0x00007f12 in ?? () from /usr/lib64/librados.so.2", true),
		Entry("keeps a signal's", "#3  <signal handler called>", true),
		Entry("cuts one with an argument's value", `#3  0x00007f12 in CephxKeyServer::set (this=0x55, key="AQB") at auth/Crypto.cc:12`, false),
		Entry("cuts one with a value and no more", "#3  main (argc=3, argv=0x7ffe)", false),
	)

	It("drops a line that is none of these", func() {
		Expect(corereport.Frames("key = whatever\nwarning: a message\n")).To(BeEmpty())
	})
})

var _ = Describe("a report", func() {
	const (
		aes    = "AQ" + "0123456789abcdefghijklmnopqrstuvwxyz" + "=="
		krb5   = "Ag" + "0123456789abcdefghijklmnopqrstuvwxyz0123456789abcdefghijk" + "="
		secret = "made-up/secret+key"
	)
	var dir string

	BeforeEach(func() {
		dir = GinkgoT().TempDir()
		Expect(os.WriteFile(filepath.Join(dir, "ceph.client.admin.keyring"), []byte("[client.admin]\n\tkey = the-admins-own-key\n\tcaps mon = \"allow *\"\n"), 0o600)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(`{"users":[{"uid":"a","secret_key":"`+secret+`"},{"uid":"b"}]}`), 0o600)).To(Succeed())
	})

	DescribeTable("is withheld when it holds a key, which the message does not give",
		func(line, reason string) {
			got := corereport.Publishable(dir, "== backtrace\n#0  f () from "+line+"\n")
			Expect(got).To(HavePrefix("corereport: WITHHELD: " + reason))
			Expect(got).NotTo(ContainSubstring(line))
		},
		Entry("an AES key", aes, "the report holds what looks like a cephx key"),
		Entry("an AES256KRB5 key", krb5, "the report holds what looks like a cephx key"),
		Entry("a keyring's line", "key = short", "the report holds what looks like a line of a keyring"),
		Entry("the cluster's admin key, whatever its form", "the-admins-own-key", "the report holds a key of the cluster's"),
		Entry("a populated user's secret key", secret, "the report holds a key of the cluster's"),
	)

	It("is published when it only names what handles keys", func() {
		text := "#0  0x00007f12 in CephxClientHandler::handle_response(int, ceph::buffer::list::iterator&) () from /usr/lib64/ceph/libceph-common.so.2\n" +
			"#1  0x00007f13 in KeyRing::from_ceph_context(CephContext*) () from /usr/lib64/ceph/libceph-common.so.2\n"
		Expect(corereport.Publishable(dir, text)).To(Equal(text))
	})

	It("has a run of 40 letters and digits cut, as an S3 secret key is, and no other", func() {
		run := strings.Repeat("aB3d", 10)
		Expect(corereport.Clean("x "+run+" "+run+"5 y", nil)).To(Equal("x <redacted> " + run + "5 y"))
	})

	DescribeTable("has the value of every flag cut, whatever the flag",
		func(text, want string) {
			Expect(corereport.Clean(text, nil)).To(Equal(want))
		},
		Entry("the word after it", "`tool --secret-key X --verbose'", "`tool --secret-key <redacted> --verbose'"),
		Entry("what is joined to it", "tool --secret=X --seed=a=b end", "tool --secret=<redacted> --seed=<redacted> end"),
		Entry("of one dash", "tool -s X end", "tool -s <redacted> end"),
		Entry("the first, with a quote before it", `sh -c '--token X' end`, "sh -c <redacted> <redacted> <redacted>"),
		Entry("one on the next line", "tool --token\nX end", "tool --token\n<redacted> end"),
		Entry("one that starts with a dash", "tool --token -X end", "tool --token <redacted> <redacted>"),
		Entry("one after a flag of no value", "tool --quiet --token X end", "tool --quiet <redacted> <redacted> end"),
		Entry("a quoted one with spaces", `tool --token "X Y Z" end`, "tool --token <redacted> <redacted> <redacted> end"),
		Entry("a quoted one joined to it", `tool --token='X Y' end`, "tool --token=<redacted> <redacted> end"),
		Entry("one with an escaped space", `tool --token X\ Y end`, "tool --token <redacted> <redacted> end"),
		Entry("one joined to it with an escaped space", `tool --token=X\ Y end`, "tool --token=<redacted> <redacted> end"),
		Entry("one cut short in its quotes", "tool --token \"X Y\nZ", "tool --token <redacted> <redacted>\n<redacted>"),
		Entry("none in an apostrophe's way", "dnf couldn't run --token X end", "dnf couldn't run --token <redacted> end"),
		Entry("none in what only has dashes", "a - b -> c == d operator-(e) f", "a - b -> c == d operator-(e) f"),
	)

	It("is withheld when there is no key of the cluster's to check it against", func() {
		Expect(corereport.Publishable(GinkgoT().TempDir(), "sound")).To(HavePrefix("corereport: WITHHELD: "))
		Expect(os.WriteFile(filepath.Join(dir, "manifest.json"), []byte("{"), 0o600)).To(Succeed())
		Expect(corereport.Publishable(dir, "sound")).To(HavePrefix("corereport: WITHHELD: reading the users' keys"))
	})
})
