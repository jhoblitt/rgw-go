package auth

import (
	"bytes"
	"context"
	"io"
	"runtime"
	"strings"
	"testing/iotest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/op"
)

// unsizedFor is chunkedFor for a payload that sends no decoded length.
func unsizedFor(src io.Reader, class payloadClass, trailer string) *chunkedReader {
	r := chunkedFor(src, class, 0, trailer)
	r.p.decoded = nil
	return r
}

// unsizedForm is one form of an aws-chunked payload, framed.
type unsizedForm struct {
	class payloadClass
	// listed is x-amz-trailer.
	listed string
	// stream is the framed payload, whose first whole bytes are what it cannot
	// do without: all but the CRLF that ends the trailer section.
	stream []byte
	whole  int
}

const (
	unsizedCRC     = "x-amz-checksum-crc32c"
	unsizedCRCLine = unsizedCRC + ":sOO8/Q==\r\n"
)

// frameUnsized frames data in chunks of at most size bytes as each form.
func frameUnsized(ctx context.Context, data string, size int) map[string]unsizedForm {
	GinkgoHelper()
	signed, sigs := signedChunks(ctx, []byte(data), size, streamSeed)
	trailerLine := "x-amz-trailer-signature:" + trailerSig(sigs[len(sigs)-1], unsizedCRC+":sOO8/Q==\n") + "\r\n"
	unsigned := unsignedChunks([]byte(data), size)
	forms := map[string]unsizedForm{
		"signed chunks":                    {class: signedClass, stream: signed},
		"signed chunks, a signed trailer":  {class: trailerSignedClass, listed: unsizedCRC, stream: withTrailer(signed, unsizedCRCLine+trailerLine+"\r\n")},
		"unsigned chunks, a trailer":       {class: unsignedClass, listed: unsizedCRC, stream: withTrailer(unsigned, unsizedCRCLine+"\r\n")},
		"unsigned chunks, no trailer sent": {class: unsignedClass, stream: unsigned},
	}
	for name, f := range forms {
		f.whole = len(f.stream) - len("\r\n")
		forms[name] = f
	}
	return forms
}

// An aws-chunked payload that sends no x-amz-decoded-content-length. No spec
// here has a length to tell a whole payload from a cut one by.
var _ = Describe("chunkedReader, a payload of unknown length", func() {
	DescribeTable("reads each form to the end of its final chunk, however the body arrives",
		func(ctx SpecContext, data string, size int) {
			for name, f := range frameUnsized(ctx, data, size) {
				for how, src := range map[string]io.Reader{
					"in one read":                  bytes.NewReader(f.stream),
					"a byte at a time":             iotest.OneByteReader(bytes.NewReader(f.stream)),
					"with io.EOF on its last read": &lastWithEOF{rest: f.stream},
				} {
					r := unsizedFor(src, f.class, f.listed)
					got, err := io.ReadAll(r)
					Expect(err).NotTo(HaveOccurred(), "%s, %s", name, how)
					Expect(string(got)).To(Equal(data), "%s, %s", name, how)
					expectEOF(r)
					if f.listed != "" {
						Expect(ask(r, unsizedCRC)).To(Equal(trailerAnswer{"sOO8/Q==", true}), "%s, %s", name, how)
					}
				}
			}
		},
		Entry("three chunks", "hello world", 5),
		Entry("one chunk", "hello", 5),
		Entry("no data, a final chunk alone", "", 5),
		Entry("chunks larger than the reader's buffer", string(bigData()), 6000),
	)

	It("refuses a body cut at any byte before the end of what its form asks for", func(ctx SpecContext) {
		const data = "hello world"
		for name, f := range frameUnsized(ctx, data, 5) {
			for n := range f.stream {
				r := unsizedFor(bytes.NewReader(f.stream[:n]), f.class, f.listed)
				got, err := io.ReadAll(r)
				Expect(data).To(HavePrefix(string(got)), "%s cut at %d", name, n)
				if n >= f.whole {
					Expect(err).NotTo(HaveOccurred(), "%s cut at %d, in the CRLF after its section", name, n)
					Expect(string(got)).To(Equal(data), "%s cut at %d", name, n)
					continue
				}
				Expect(err).To(HaveOccurred(), "%s cut at %d of %d reads as whole", name, n, f.whole)
				_, again := r.Read(make([]byte, 1))
				Expect(again).To(MatchError(err), "%s cut at %d, sticky", name, n)
				Expect(ask(r, unsizedCRC)).To(Equal(trailerAnswer{}), "%s cut at %d keeps a trailer", name, n)
			}
		}
	})

	It("reports the end of a body between two chunks as one cut short", func(ctx SpecContext) {
		for name, f := range frameUnsized(ctx, "hello world", 5) {
			cut := dataIndex(f.stream, "hello") + len("hello\r\n")
			_, err := io.ReadAll(unsizedFor(bytes.NewReader(f.stream[:cut]), f.class, f.listed))
			Expect(err).To(MatchError(io.ErrUnexpectedEOF), name)
		}
		_, err := io.ReadAll(unsizedFor(strings.NewReader(""), signedClass, ""))
		Expect(err).To(MatchError(io.ErrUnexpectedEOF), "a body of nothing holds no final chunk")
	})

	// The signature covers every byte of a signed payload but the CRLFs, the
	// case of a size's hex digits and what follows the trailers: another byte
	// anywhere is refused, or reads as what was signed.
	It("reads a signed payload with any one byte changed as what was signed, or refuses it", func(ctx SpecContext) {
		const data = "hello world, twice eleven"
		for _, name := range []string{"signed chunks", "signed chunks, a signed trailer"} {
			f := frameUnsized(ctx, data, 10)[name]
			accepted := 0
			for i := range f.whole {
				for _, flip := range []byte{0x01, 0x20, 0x80} {
					changed := bytes.Clone(f.stream)
					changed[i] ^= flip
					r := unsizedFor(bytes.NewReader(changed), f.class, f.listed)
					got, err := io.ReadAll(r)
					if err != nil {
						continue
					}
					accepted++
					Expect(string(got)).To(Equal(data), "%s, byte %d ^ %#x", name, i, flip)
					if f.listed != "" {
						Expect(ask(r, unsizedCRC)).To(Equal(trailerAnswer{"sOO8/Q==", true}), "%s, byte %d ^ %#x", name, i, flip)
					}
				}
			}
			Expect(accepted).To(Equal(2), "%s: the two chunk sizes spelt A", name)
		}
	})

	DescribeTable("refuses a signed payload whose chunks are not all there, in order, before the final chunk the signer made",
		func(ctx SpecContext, change func(frames [][]byte) [][]byte) {
			_, sigs := signedChunks(ctx, []byte("aaaaabbbbbccccc"), 5, streamSeed)
			frames := [][]byte{
				chunkFrame([]byte("aaaaa"), sigs[0]), chunkFrame([]byte("bbbbb"), sigs[1]), chunkFrame([]byte("ccccc"), sigs[2]),
				chunkFrame(nil, sigs[3]),
			}
			got, err := io.ReadAll(unsizedFor(bytes.NewReader(bytes.Join(frames, nil)), signedClass, ""))
			Expect(err).NotTo(HaveOccurred())
			Expect(string(got)).To(Equal("aaaaabbbbbccccc"))

			_, err = io.ReadAll(unsizedFor(bytes.NewReader(bytes.Join(change(frames), nil)), signedClass, ""))
			Expect(err).To(MatchError(op.ErrSignatureDoesNotMatch))
		},
		Entry("the last data chunk left out", func(f [][]byte) [][]byte { return [][]byte{f[0], f[1], f[3]} }),
		Entry("the first left out", func(f [][]byte) [][]byte { return [][]byte{f[1], f[2], f[3]} }),
		Entry("two swapped", func(f [][]byte) [][]byte { return [][]byte{f[1], f[0], f[2], f[3]} }),
		Entry("one sent twice", func(f [][]byte) [][]byte { return [][]byte{f[0], f[0], f[1], f[2], f[3]} }),
		Entry("a final chunk of the sender's own after the first", func(f [][]byte) [][]byte {
			return [][]byte{f[0], chunkFrame(nil, zeroSig)}
		}),
		Entry("the first chunk's signature on the final one", func(f [][]byte) [][]byte {
			_, sig, _ := bytes.Cut(f[0], []byte(chunkSigPrefix))
			return [][]byte{f[0], chunkFrame(nil, string(sig[:chunkSigLen]))}
		}),
		Entry("every data chunk left out", func(f [][]byte) [][]byte { return [][]byte{f[3]} }),
	)

	It("refuses a payload without a trailer that x-amz-trailer lists, whatever its form", func(ctx SpecContext) {
		signed, sigs := signedChunks(ctx, []byte("hello"), 5, streamSeed)
		final := sigs[len(sigs)-1]
		_, err := io.ReadAll(unsizedFor(bytes.NewReader(unsignedChunks([]byte("hello"), 5)), unsignedClass, unsizedCRC))
		Expect(err).To(MatchError(op.ErrInvalidArgument), "none of one")
		_, err = io.ReadAll(unsizedFor(bytes.NewReader(withTrailer(unsignedChunks([]byte("hello"), 5), unsizedCRCLine+"\r\n")), unsignedClass, unsizedCRC+",x-amz-meta-b"))
		Expect(err).To(MatchError(op.ErrInvalidArgument), "one of two")
		none := withTrailer(signed, "x-amz-trailer-signature:"+trailerSig(final, "")+"\r\n\r\n")
		_, err = io.ReadAll(unsizedFor(bytes.NewReader(none), trailerSignedClass, unsizedCRC))
		Expect(err).To(MatchError(op.ErrInvalidArgument), "none of one, under a signature over none")
		_, err = io.ReadAll(unsizedFor(bytes.NewReader(signed), trailerSignedClass, ""))
		Expect(err).To(MatchError(op.ErrSignatureDoesNotMatch), "no trailer signature")
	})

	It("reads nothing after the final chunk as data, and takes no more than a trailer section there", func(ctx SpecContext) {
		for name, f := range frameUnsized(ctx, "hello", 5) {
			again := append(bytes.Clone(f.stream), f.stream...)
			got, err := io.ReadAll(unsizedFor(bytes.NewReader(again), f.class, f.listed))
			Expect(err).NotTo(HaveOccurred(), name)
			Expect(string(got)).To(Equal("hello"), "%s: a second payload behind the first", name)

			long := append(bytes.Clone(f.stream), bytes.Repeat([]byte("x"), maxTrailerSection)...)
			_, err = io.ReadAll(unsizedFor(bytes.NewReader(long), f.class, f.listed))
			Expect(err).To(MatchError(op.ErrLimitExceeded), name)
		}
	})

	It("delivers a chunk before the next one arrives, holding none of the payload", func(ctx SpecContext) {
		const chunk, chunks = 64 << 10, 1 << 10
		frame := append(append([]byte("10000\r\n"), make([]byte, chunk)...), "\r\n"...)
		body := make([]io.Reader, 0, chunks+1)
		for range chunks {
			body = append(body, bytes.NewReader(frame))
		}
		body = append(body, strings.NewReader("0\r\n\r\n"))
		r := unsizedFor(io.MultiReader(body...), unsignedClass, "")
		buf := make([]byte, 32<<10)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		n, err := io.CopyBuffer(struct{ io.Writer }{io.Discard}, r, buf)
		runtime.ReadMemStats(&after)
		Expect(err).NotTo(HaveOccurred())
		Expect(n).To(BeEquivalentTo(chunk * chunks))
		Expect(after.TotalAlloc-before.TotalAlloc).To(BeNumerically("<", 1<<20), "of a 64 MiB payload")
	})

	It("allocates nothing for the size a chunk declares", func() {
		r := unsizedFor(strings.NewReader("ffffffffffffffff\r\nhello"), unsignedClass, "")
		got, err := io.ReadAll(r)
		Expect(string(got)).To(Equal("hello"))
		Expect(err).To(MatchError(io.ErrUnexpectedEOF))
	})
})
