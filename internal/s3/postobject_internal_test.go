package s3

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

// formAuth answers every form with err.
type formAuth struct {
	AuthenticatorFunc
	err error
}

func (a formAuth) AuthenticateBrowserUpload(context.Context, op.BrowserUploadCredentials) (*op.AuthResult, error) {
	return nil, a.err
}

// readerFunc is a body that a spec sends piece by piece.
type readerFunc func(p []byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

var _ = Describe("a POST object's form", storeless.Spec, func() {
	It("holds a field to rgw_max_chunk_size", func(ctx SpecContext) {
		read := func(conf string) error {
			body := "--B\r\nContent-Disposition: form-data; name=\"key\"\r\n\r\n" + strings.Repeat("k", 1001) +
				"\r\n--B\r\nContent-Disposition: form-data; name=\"file\"\r\n\r\n"
			f := &postForm{r: &op.Request{
				Env:    &op.Env{Conf: cephconf.NewOptions(cephconf.MapGetter{"rgw_max_chunk_size": conf})},
				Header: http.Header{"Content-Type": {"multipart/form-data; boundary=B"}}, Body: strings.NewReader(body),
			}}
			_, err := f.read(ctx)
			return err
		}
		Expect(read("1001")).To(Succeed())
		Expect(read("1000")).To(MatchError(errFormNoBoundary))
	})
})

var _ = Describe("a POST form's share of the memory budget", storeless.Spec, func() {
	reading := func(body string, limit int64) (*formReader, *[]int64) {
		GinkgoHelper()
		fr, err := newFormReader(strings.NewReader(body), "multipart/form-data; boundary=B", 4<<20)
		Expect(err).NotTo(HaveOccurred())
		var asked []int64
		fr.hold = func(n int64) error {
			if n > limit {
				return op.ErrSlowDown
			}
			asked = append(asked, n)
			return nil
		}
		return fr, &asked
	}
	last := func(asked *[]int64) int64 { return (*asked)[len(*asked)-1] }
	field := func(name string, n int) string {
		return "--B\r\nContent-Disposition: form-data; name=\"" + name + "\"\r\n\r\n" + strings.Repeat("v", n) + "\r\n"
	}
	const file = "--B\r\nContent-Disposition: form-data; name=\"file\"\r\n\r\ndata"

	It("follows what the client has sent until the fields are judged, then what is kept", func() {
		body := field("key", 300<<10) + file
		for _, step := range []int{1, 700, 1 << 20} {
			fr, asked := reading("", 1<<40)
			sent := 0
			fr.body = readerFunc(func(p []byte) (int, error) {
				Expect(last(asked)).To(And(BeNumerically(">=", formFieldCost*sent), BeNumerically("<=", 1024+(formFieldCost+2)*sent)),
					"while a client that has sent %d bytes sends no more", sent)
				n := copy(p[:min(step, len(p))], body[sent:])
				sent += n
				return n, nil
			})
			_, _, err := fr.Fields()
			Expect(err).NotTo(HaveOccurred())
			Expect(last(asked)).To(BeNumerically(">=", formFieldCost*len(field("key", 300<<10))))
			fr.judged(1000)
			Expect(last(asked)).To(BeEquivalentTo(len(fr.buf) + 2000))
		}
	})

	It("lets the buffer grow for a file that fills it, and reads the file without where there is no room", func() {
		data := strings.Repeat("d", 1<<20)
		for limit, size := range map[int64]int{1 << 40: formBufSize, 5000: 4096} {
			fr, _ := reading(field("key", 1)+strings.TrimSuffix(file, "data")+data+"\r\n--B--\r\n", 1<<40)
			_, f, err := fr.Fields()
			Expect(err).NotTo(HaveOccurred())
			fr.judged(10)
			hold := fr.hold
			fr.hold = func(n int64) error {
				if n > limit {
					return op.ErrSlowDown
				}
				return hold(n)
			}
			got, err := io.ReadAll(f)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(got)).To(Equal(data))
			Expect(fr.buf).To(HaveLen(size))
		}
	})

	It("grows with the fields before they are read, and is refused with them", func() {
		body := field("a", 1<<20) + file + "\r\n--B--\r\n"
		fr, asked := reading(body, 1<<40)
		_, _, err := fr.Fields()
		Expect(err).NotTo(HaveOccurred())
		Expect(last(asked)).To(BeNumerically(">", 8<<20))
		fr, _ = reading(body, 3<<20)
		_, _, err = fr.Fields()
		Expect(err).To(MatchError(op.ErrSlowDown))
		Expect(fr.read).To(BeNumerically("<", 1<<20), "the rest is not read")
	})

	It("covers a header line after the file while it is read", func() {
		body := field("a", 1) + file + "\r\n--B\r\nX: " + strings.Repeat("v", 1<<20) + "\r\n\r\n\r\n--B--\r\n"
		fr, asked := reading(body, 1<<40)
		_, _, err := fr.Fields()
		Expect(err).NotTo(HaveOccurred())
		fr.judged(10)
		Expect(fr.Drain()).To(Succeed())
		Expect(*asked).To(ContainElement(BeNumerically(">", 2<<20)))
		Expect(last(asked)).To(BeEquivalentTo(len(fr.buf)+20), "the line is let go of")
		Expect(fr.line).To(BeNil())

		fr, _ = reading(body, 1<<20)
		_, _, err = fr.Fields()
		Expect(err).NotTo(HaveOccurred())
		fr.judged(10)
		Expect(fr.Drain()).To(MatchError(op.ErrSlowDown))
	})
})

// heapAuth refuses every form, after it calls at.
type heapAuth struct {
	AuthenticatorFunc
	at func()
}

func (a heapAuth) AuthenticateBrowserUpload(context.Context, op.BrowserUploadCredentials) (*op.AuthResult, error) {
	a.at()
	return nil, op.ErrAccessDenied
}

// heldShare is a share with room for anything.
type heldShare struct{ n int64 }

func (s *heldShare) Hold(_ context.Context, n int64) error {
	s.n = n
	return nil
}

// formHeapSpec runs only in the process that the spec before it starts, which
// sets formHeapEnv.
const (
	formHeapSpec = "is no less than the heap of the shortest fields"
	formHeapEnv  = "RGW_GO_TEST_FORM_HEAP"
)

var _ = Describe("a POST form's charge", storeless.Spec, func() {
	// The heap is the whole process's: another spec's goroutines, pools and
	// connections, let go of at any time, would count.
	It("is held to what its fields hold, in a process of its own", func(ctx SpecContext) {
		self, err := os.Executable()
		Expect(err).NotTo(HaveOccurred())
		cmd := exec.CommandContext(ctx, self, "-test.run=^TestS3$", "-ginkgo.no-color", "-ginkgo.fail-on-empty", "-ginkgo.focus="+formHeapSpec) //nolint:gosec // this binary
		cmd.Env = append(os.Environ(), formHeapEnv+"=1")
		out, err := cmd.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), "%s", out)
	}, NodeTimeout(2*time.Minute))

	if os.Getenv(formHeapEnv) == "" {
		return
	}
	It(formHeapSpec, func(ctx SpecContext) {
		live := func() int64 {
			// A sync.Pool keeps what it holds through one collection.
			runtime.GC()
			runtime.GC()
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			return int64(m.HeapAlloc) //nolint:gosec // a heap is no 8 EiB
		}
		// The shortest part there is, under an empty boundary.
		field := func(name, value string) string {
			return "--\r\ncontent-disposition:;name=" + name + "\r\n\r\n" + value + "\r\n"
		}
		bucket := &op.BucketRecord{Info: meta.BucketInfo{Bucket: meta.BucketID{Name: "plain"}}}
		var share *heldShare
		env := &op.Env{
			Metrics: op.NopMetrics{}, Now: time.Now, Conf: cephconf.NewOptions(cephconf.MapGetter{}),
			FormShare: func(context.Context) op.MemoryShare { return share },
		}
		threads := func() int {
			n, _ := runtime.ThreadCreateProfile(nil)
			return n
		}
		// measure is what the reader, the handler's hooks and the op hold of form
		// as its credentials are verified: ReadForm is all of the op that comes
		// before, but the load of the bucket. A thread that the runtime starts meanwhile is on the heap too,
		// so that reading is taken again.
		measure := func(form string) int64 {
			GinkgoHelper()
			for range 50 {
				share = &heldShare{}
				r := &op.Request{
					ID: "tx1", Method: http.MethodPost, Bucket: "plain", Header: http.Header{"Content-Type": {"multipart/form-data; boundary="}},
					Query: url.Values{}, Body: strings.NewReader(form), ContentLength: int64(len(form)), Identity: op.Anonymous(), Env: env, BucketRec: bucket,
				}
				var before, at int64
				auth := heapAuth{at: func() { at = live() }}
				started := threads()
				before = live()
				Expect(newPostObject(r, auth).ReadForm(ctx, r)).To(MatchError(op.ErrAccessDenied))
				if threads() == started {
					return at - before
				}
			}
			Fail("the runtime started a thread during every reading")
			return 0
		}
		// The maps that hold the fields double past 896 of them, and hold the
		// most for their bytes just after. A name in upper case is held folded too.
		for _, prefix := range []string{"X-AMZ-META-", "x-amz-meta-", "X", "X-AMZ-SERVER-SIDE-ENCRYPTION"} {
			for _, n := range []int{449, 897, 1793} {
				var b strings.Builder
				for i := range n {
					b.WriteString(field(prefix+strconv.FormatInt(int64(i), 36), ""))
				}
				b.WriteString(field("key", "k") + field("policy", "eA==") + field("awsaccesskeyid", "AK") + field("signature", "x") + field("file", "data") + "----")
				form := b.String()
				held := measure(form)
				GinkgoWriter.Printf("%d fields named %s: %d bytes hold %d, charged %d\n", n, prefix, len(form), held, share.n)
				Expect(held).To(And(BeNumerically(">", 0), BeNumerically("<=", share.n)), "%d fields named %s", n, prefix)
			}
		}
	})
})

var _ = Describe("a POST form the authenticator cannot judge", storeless.Spec, func() {
	It("is answered with the error's code alone, which is all that is logged", func(ctx SpecContext) {
		var logged bytes.Buffer
		old := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug})))
		DeferCleanup(slog.SetDefault, old)
		f := &postForm{r: &op.Request{}, auth: formAuth{err: errors.New("reading users.keys/AKSECRET")}}
		err := f.authenticate(ctx, op.BrowserUploadCredentials{})
		Expect(err).To(MatchError(op.ErrInternalError))
		Expect(err.Error()).NotTo(ContainSubstring("AKSECRET"))
		Expect(logged.String()).To(And(ContainSubstring("InternalError"), Not(ContainSubstring("AKSECRET"))))
	})
})
