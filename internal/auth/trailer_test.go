package auth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"strings"
	"testing/iotest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/op"
)

// trailerSig computes the trailer signature the way the AWS documentation
// describes it, independently of chunked.go's helpers.
func trailerSig(finalChunkSig, canonical string) string {
	sum := sha256.Sum256([]byte(canonical))
	sts := "AWS4-HMAC-SHA256-TRAILER\n" + streamDate + "\n" + streamScope + "\n" + finalChunkSig + "\n" + hex.EncodeToString(sum[:])
	return hex.EncodeToString(hmacSHA256(signingKeyV4(testSecret, streamScope), []byte(sts)))
}

var _ = Describe("chunkedReader, trailers", func() {
	const crc = "x-amz-checksum-crc32c:sOO8/Q==\r\n"

	// signedHello is a signed one-chunk stream of "hello" and its final chunk
	// signature.
	signedHello := func(ctx context.Context) (stream []byte, final string) {
		stream, sigs := signedChunks(ctx, []byte("hello"), 5, streamSeed)
		return stream, sigs[len(sigs)-1]
	}

	DescribeTable("verifies a signed trailer chained from the final chunk signature and delivers the payload",
		func(ctx SpecContext, data string) {
			stream, sigs := signedChunks(ctx, []byte(data), 5, streamSeed)
			stream = withTrailer(stream, crc+"x-amz-trailer-signature:"+trailerSig(sigs[len(sigs)-1], "x-amz-checksum-crc32c:sOO8/Q==\n")+"\r\n\r\n")
			r := chunkedFor(bytes.NewReader(stream), trailerSignedClass, uint64(len(data)), "x-amz-checksum-crc32c")
			got, err := io.ReadAll(r)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(got)).To(Equal(data))
			expectEOF(r)
		},
		Entry("after one data chunk", "hello"),
		Entry("after three data chunks", "hello world"),
		Entry("after no data at all", ""),
	)

	It("rejects a wrong or missing trailer signature when the form requires one", func(ctx SpecContext) {
		stream, _ := signedHello(ctx)
		bad := withTrailer(stream, crc+"x-amz-trailer-signature:"+zeroSig+"\r\n\r\n")
		r := chunkedFor(bytes.NewReader(bad), trailerSignedClass, 5, "x-amz-checksum-crc32c")
		got, err := io.ReadAll(r)
		Expect(err).To(MatchError(op.ErrSignatureDoesNotMatch))
		Expect(string(got)).To(Equal("hello"))
		_, err = r.Read(make([]byte, 1))
		Expect(err).To(MatchError(op.ErrSignatureDoesNotMatch), "sticky")
		missing := withTrailer(stream, crc+"\r\n")
		_, err = io.ReadAll(chunkedFor(bytes.NewReader(missing), trailerSignedClass, 5, "x-amz-checksum-crc32c"))
		Expect(err).To(MatchError(op.ErrSignatureDoesNotMatch))
		empty := withTrailer(stream, crc+"x-amz-trailer-signature:\r\n\r\n")
		_, err = io.ReadAll(chunkedFor(bytes.NewReader(empty), trailerSignedClass, 5, "x-amz-checksum-crc32c"))
		Expect(err).To(MatchError(op.ErrSignatureDoesNotMatch))
	})

	It("signs only the trailers x-amz-trailer announced, in name order", func(ctx SpecContext) {
		stream, final := signedHello(ctx)
		section := "x-amz-checksum-sha256:LPJNul+wow4m6DsqxbninhsWHlwfp0JecwQzYpOLmCQ=\r\n" + crc + "x-amz-unlisted:ignored\r\n"
		canonical := "x-amz-checksum-crc32c:sOO8/Q==\nx-amz-checksum-sha256:LPJNul+wow4m6DsqxbninhsWHlwfp0JecwQzYpOLmCQ=\n"
		stream = withTrailer(stream, section+"x-amz-trailer-signature:"+trailerSig(final, canonical)+"\r\n\r\n")
		_, err := io.ReadAll(chunkedFor(bytes.NewReader(stream), trailerSignedClass, 5, "x-amz-checksum-sha256,x-amz-checksum-crc32c"))
		Expect(err).NotTo(HaveOccurred())
	})

	It("signs an empty header set when x-amz-trailer is absent, as radosgw does", func(ctx SpecContext) {
		stream, final := signedHello(ctx)
		stream = withTrailer(stream, crc+"x-amz-trailer-signature:"+trailerSig(final, "")+"\r\n\r\n")
		_, err := io.ReadAll(chunkedFor(bytes.NewReader(stream), trailerSignedClass, 5, ""))
		Expect(err).NotTo(HaveOccurred())
	})

	It("signs the value after the first colon of a trailer line, untrimmed", func(ctx SpecContext) {
		stream, final := signedHello(ctx)
		const line = "x-amz-checksum-crc32c: sOO8:/Q== \r\n"
		stream = withTrailer(stream, line+"x-amz-trailer-signature:"+trailerSig(final, "x-amz-checksum-crc32c: sOO8:/Q== \n")+"\r\n\r\n")
		_, err := io.ReadAll(chunkedFor(bytes.NewReader(stream), trailerSignedClass, 5, "x-amz-checksum-crc32c"))
		Expect(err).NotTo(HaveOccurred())
	})

	It("takes the first of repeated lines", func(ctx SpecContext) {
		stream, final := signedHello(ctx)
		sig := trailerSig(final, "x-amz-checksum-crc32c:sOO8/Q==\n")
		section := crc + "x-amz-checksum-crc32c:AAAAAA==\r\n" + "x-amz-trailer-signature:" + sig + "\r\nx-amz-trailer-signature:" + zeroSig + "\r\n\r\n"
		_, err := io.ReadAll(chunkedFor(bytes.NewReader(withTrailer(stream, section)), trailerSignedClass, 5, "x-amz-checksum-crc32c"))
		Expect(err).NotTo(HaveOccurred())
	})

	It("accepts the signature line before the trailers it covers", func(ctx SpecContext) {
		stream, final := signedHello(ctx)
		stream = withTrailer(stream, "x-amz-trailer-signature:"+trailerSig(final, "x-amz-checksum-crc32c:sOO8/Q==\n")+"\r\n"+crc+"\r\n")
		_, err := io.ReadAll(chunkedFor(bytes.NewReader(stream), trailerSignedClass, 5, "x-amz-checksum-crc32c"))
		Expect(err).NotTo(HaveOccurred())
	})

	DescribeTable("signs each trailer line once when x-amz-trailer repeats or overlaps names",
		func(ctx SpecContext, announced string) {
			stream, final := signedHello(ctx)
			stream = withTrailer(stream, crc+"x-amz-trailer-signature:"+trailerSig(final, "x-amz-checksum-crc32c:sOO8/Q==\n")+"\r\n\r\n")
			_, err := io.ReadAll(chunkedFor(bytes.NewReader(stream), trailerSignedClass, 5, announced))
			Expect(err).NotTo(HaveOccurred())
		},
		Entry("a name listed twice", "x-amz-checksum-crc32c,x-amz-checksum-crc32c"),
		Entry("one name and its tail", "x-amz-checksum-crc32c,crc32c"),
	)

	It("keeps an error the body returns inside the section, with no trailer verdict", func(ctx SpecContext) {
		stream, final := signedHello(ctx)
		stream = withTrailer(stream, crc+"x-amz-trailer-signature:"+trailerSig(final, "x-amz-checksum-crc32c:sOO8/Q==\n")+"\r\n\r\n")
		cut := bytes.Index(stream, []byte("x-amz-trailer-signature:")) + len("x-amz-trailer-signature:")
		body := io.MultiReader(bytes.NewReader(stream[:cut]), iotest.ErrReader(io.ErrUnexpectedEOF))
		got, err := io.ReadAll(chunkedFor(body, trailerSignedClass, 5, "x-amz-checksum-crc32c"))
		Expect(string(got)).To(Equal("hello"))
		Expect(err).To(MatchError(io.ErrUnexpectedEOF), "not SignatureDoesNotMatch")
	})

	It("chains the trailer signature from the final chunk signature it computes, the declared one not compared", func(ctx SpecContext) {
		stream, final := signedHello(ctx)
		forged := strings.Repeat("f", chunkSigLen)
		stream = bytes.Replace(stream, []byte("0"+chunkSigPrefix+final), []byte("0"+chunkSigPrefix+forged), 1)
		computed := withTrailer(stream, crc+"x-amz-trailer-signature:"+trailerSig(final, "x-amz-checksum-crc32c:sOO8/Q==\n")+"\r\n\r\n")
		_, err := io.ReadAll(chunkedFor(bytes.NewReader(computed), trailerSignedClass, 5, "x-amz-checksum-crc32c"))
		Expect(err).NotTo(HaveOccurred())
		declared := withTrailer(stream, crc+"x-amz-trailer-signature:"+trailerSig(forged, "x-amz-checksum-crc32c:sOO8/Q==\n")+"\r\n\r\n")
		_, err = io.ReadAll(chunkedFor(bytes.NewReader(declared), trailerSignedClass, 5, "x-amz-checksum-crc32c"))
		Expect(err).To(MatchError(op.ErrSignatureDoesNotMatch))
	})

	It("checks the last data chunk before the trailer", func(ctx SpecContext) {
		stream, final := signedHello(ctx)
		stream = withTrailer(stream, crc+"x-amz-trailer-signature:"+trailerSig(final, "x-amz-checksum-crc32c:sOO8/Q==\n")+"\r\n\r\n")
		stream[dataIndex(stream, "hello")] = 'j'
		got, err := io.ReadAll(chunkedFor(bytes.NewReader(stream), trailerSignedClass, 5, "x-amz-checksum-crc32c"))
		Expect(string(got)).To(Equal("jello"))
		Expect(err).To(MatchError(op.ErrContentSHA256Mismatch))
	})

	DescribeTable("takes the trailer signature only from a line of its own",
		func(ctx SpecContext, section func(sig string) string) {
			stream, final := signedHello(ctx)
			stream = withTrailer(stream, section(trailerSig(final, "")))
			_, err := io.ReadAll(chunkedFor(bytes.NewReader(stream), trailerSignedClass, 5, ""))
			Expect(err).To(MatchError(op.ErrSignatureDoesNotMatch))
		},
		Entry("not from another line's value", func(sig string) string {
			return "x-amz-meta-note:x-amz-trailer-signature:" + sig + "\r\n\r\n"
		}),
		Entry("not from a line whose name only ends in it", func(sig string) string {
			return "xx-amz-trailer-signature:" + sig + "\r\n\r\n"
		}),
		Entry("not from a line the body ends inside, before its CRLF", func(sig string) string {
			return "x-amz-trailer-signature:" + sig
		}),
	)

	DescribeTable("takes an announced trailer only from a line that bears exactly its name",
		func(ctx SpecContext, announced, line string) {
			stream, final := signedHello(ctx)
			stream = withTrailer(stream, line+"x-amz-trailer-signature:"+trailerSig(final, "")+"\r\n\r\n")
			_, err := io.ReadAll(chunkedFor(bytes.NewReader(stream), trailerSignedClass, 5, announced))
			Expect(err).NotTo(HaveOccurred(), "the signature covers no trailer")
		},
		Entry("not from a longer name", "x-amz-checksum-crc32c", "x-amz-checksum-crc32c-extra:sOO8/Q==\r\n"),
		Entry("not from a name it is the tail of", "checksum-crc32c", crc),
		Entry("not from a line without a colon", "x-amz-checksum-crc32c", "x-amz-checksum-crc32c sOO8/Q==\r\n"),
		Entry("not from a nameless line, for which a trailing comma lists nothing", "x-amz-checksum-crc32c,", ":sOO8/Q==\r\n"),
	)

	// The canonical trailers hold a value as sent, where the canonical headers
	// fold it.
	It("covers a trailer's value with its white space unfolded", func(ctx SpecContext) {
		stream, final := signedHello(ctx)
		for line, want := range map[string]error{"x-amz-meta-a: b  c": nil, "x-amz-meta-a: b c": op.ErrSignatureDoesNotMatch, "x-amz-meta-a:b  c": op.ErrSignatureDoesNotMatch} {
			signed := withTrailer(stream, line+"\r\nx-amz-trailer-signature:"+trailerSig(final, "x-amz-meta-a: b  c\n")+"\r\n\r\n")
			r := chunkedFor(bytes.NewReader(signed), trailerSignedClass, 5, "x-amz-meta-a")
			_, err := io.ReadAll(r)
			if want != nil {
				Expect(err).To(MatchError(want), line)
				continue
			}
			Expect(err).NotTo(HaveOccurred(), line)
			Expect(ask(r, "x-amz-meta-a")).To(Equal(trailerAnswer{" b  c", true}))
		}
	})

	It("does not validate the checksum value and ignores a trailer on the plain streaming form", func(ctx SpecContext) {
		stream, final := signedHello(ctx)
		const wrongCRC = "x-amz-checksum-crc32c:AAAAAA==\r\n"
		signed := withTrailer(stream, wrongCRC+"x-amz-trailer-signature:"+trailerSig(final, "x-amz-checksum-crc32c:AAAAAA==\n")+"\r\n\r\n")
		r := chunkedFor(bytes.NewReader(signed), trailerSignedClass, 5, "x-amz-checksum-crc32c")
		_, err := io.ReadAll(r)
		Expect(err).NotTo(HaveOccurred())
		Expect(ask(r, "x-amz-checksum-crc32c")).To(Equal(trailerAnswer{"AAAAAA==", true}), "kept unvalidated")
		unrequired := withTrailer(stream, wrongCRC+"x-amz-trailer-signature:"+zeroSig+"\r\n\r\n")
		r = chunkedFor(bytes.NewReader(unrequired), signedClass, 5, "x-amz-checksum-crc32c")
		_, err = io.ReadAll(r)
		Expect(err).NotTo(HaveOccurred())
		Expect(ask(r, "x-amz-checksum-crc32c")).To(BeZero(), "the plain streaming form offers no trailer")
	})

	It("decodes the unsigned aws-chunked form the Go SDK sends and requires no signatures", func() {
		stream := "5\r\nhello\r\n6\r\n world\r\n0\r\n" + crc + "\r\n"
		got, err := io.ReadAll(chunkedFor(strings.NewReader(stream), unsignedClass, 11, "x-amz-checksum-crc32c"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(got)).To(Equal("hello world"))
		withExt := "5;ext=1\r\nhello\r\n0\r\n\r\n"
		got, err = io.ReadAll(chunkedFor(strings.NewReader(withExt), unsignedClass, 5, ""))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(got)).To(Equal("hello"))
	})

	It("accepts a 290-byte signed SHA512 trailer section, which radosgw's 256-byte buffer cuts off", func(ctx SpecContext) {
		stream, final := signedHello(ctx)
		const sha512 = "x-amz-checksum-sha512:m3HSJL1i83hdltRq0+o9czGb+8KJDKra4t/3JRlnPKcjI8PZm6XBHXx6zG4UuMXaDEZjR1wuXDre9G9zvN7AQw=="
		stream = withTrailer(stream, sha512+"\r\nx-amz-trailer-signature:"+trailerSig(final, sha512+"\n")+"\r\n\r\n")
		dataEnd := bytes.Index(stream, []byte("hello")) + len("hello")
		Expect(len(stream)-dataEnd).To(Equal(290), "the CRLF, the final chunk line and the section, as radosgw counts them")
		got, err := io.ReadAll(chunkedFor(bytes.NewReader(stream), trailerSignedClass, 5, "x-amz-checksum-sha512"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(got)).To(Equal("hello"))
	})
})

// trailerAnswer is what Trailer returns, so that a failure prints both.
type trailerAnswer struct {
	value string
	found bool
}

func ask(t op.Trailers, name string) trailerAnswer {
	v, ok := t.Trailer(name)
	return trailerAnswer{v, ok}
}

// The CRC32 trailer of "hello": its name, value, section line and
// canonical form, and what Trailer answers for it.
const (
	crc32Name  = "x-amz-checksum-crc32"
	helloCRC32 = "NhCmhg=="
	crc32Line  = crc32Name + ":" + helloCRC32 + "\r\n"
	crc32Canon = crc32Name + ":" + helloCRC32 + "\n"
	// crc32LFLine is the line as minio-go ends it.
	crc32LFLine = crc32Name + ":" + helloCRC32 + "\n\r\n"
	// fakeLine is chunk data that reads as a trailer line.
	fakeLine = crc32Name + ":AAAAAA==\r\n"
)

var helloCRC = trailerAnswer{helloCRC32, true}

var _ = Describe("chunkedReader, trailer values", func() {
	// signedWith is a signed stream of data in chunks of at most size bytes
	// whose trailer section is lines, a trailer signature over canonical and
	// the closing CRLF.
	signedWith := func(ctx context.Context, data string, size int, lines, canonical string) []byte {
		stream, sigs := signedChunks(ctx, []byte(data), size, streamSeed)
		return withTrailer(stream, lines+"x-amz-trailer-signature:"+trailerSig(sigs[len(sigs)-1], canonical)+"\r\n\r\n")
	}
	// unsignedWith is an unsigned stream of data in chunks of at most size
	// bytes whose trailer section is lines and the closing CRLF.
	unsignedWith := func(data string, size int, lines string) []byte {
		return withTrailer(unsignedChunks([]byte(data), size), lines+"\r\n")
	}
	helloWith := func(ctx context.Context, class payloadClass, lines, canonical string) []byte {
		if class.trailerSignature {
			return signedWith(ctx, "hello", 5, lines, canonical)
		}
		return unsignedWith("hello", 5, lines)
	}
	readHello := func(r io.Reader) {
		got, err := io.ReadAll(r)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(got)).To(Equal("hello"))
	}

	DescribeTable("offers a listed CRC32 trailer once the body has ended",
		func(ctx SpecContext, class payloadClass) {
			r := chunkedFor(bytes.NewReader(helloWith(ctx, class, crc32Line, crc32Canon)), class, 5, crc32Name)
			readHello(r)
			Expect(ask(r, crc32Name)).To(Equal(helloCRC))
		},
		Entry("the signed-trailer payload", trailerSignedClass),
		Entry("the unsigned-trailer payload", unsignedClass),
	)

	// The white space HTTP allows around a list's members is no part of a
	// name, so the trailer is kept and a signed payload's trailer signature
	// covers it, where radosgw keeps the white space in the name and finds
	// no line bearing it (docs/ceph-upstream-bugs.md, "radosgw splits
	// x-amz-trailer on commas alone, so a name listed after white space is
	// never found"). The first six entries are lists a client can send; the
	// last two put white space at the value's ends, which net/http strips
	// from a header value, so they hold the reader to the rule rather than
	// reproduce a request.
	DescribeTable("offers a listed CRC32 trailer whose name the list writes with white space around it",
		func(ctx SpecContext, class payloadClass, listed string) {
			r := chunkedFor(bytes.NewReader(helloWith(ctx, class, crc32Line, crc32Canon)), class, 5, listed)
			readHello(r)
			Expect(ask(r, crc32Name)).To(Equal(helloCRC))
		},
		Entry("after a comma and a space, signed", trailerSignedClass, "x-amz-meta-note, "+crc32Name),
		Entry("after a comma and a space, unsigned", unsignedClass, "x-amz-meta-note, "+crc32Name),
		Entry("after a comma and a tab, signed", trailerSignedClass, "x-amz-meta-note,\t"+crc32Name),
		Entry("after a comma and a tab, unsigned", unsignedClass, "x-amz-meta-note,\t"+crc32Name),
		Entry("before a space and the comma, signed", trailerSignedClass, crc32Name+" ,x-amz-meta-note"),
		Entry("before a space and the comma, unsigned", unsignedClass, crc32Name+" ,x-amz-meta-note"),
		Entry("between spaces and tabs at the value's ends, signed, which no client sends", trailerSignedClass, " \t"+crc32Name+" \t, x-amz-meta-note"),
		Entry("in a list whose other member is white space alone, unsigned, which no client sends", unsignedClass, " "+crc32Name+" , \t"),
	)

	DescribeTable("answers not found until the Read that returns io.EOF, and never from the data",
		func(ctx SpecContext, class payloadClass) {
			data := fakeLine + "hello"
			var stream []byte
			if class.trailerSignature {
				stream = signedWith(ctx, data, len(fakeLine), crc32Line, crc32Canon)
			} else {
				stream = unsignedWith(data, len(fakeLine), crc32Line)
			}
			r := chunkedFor(bytes.NewReader(stream), class, uint64(len(data)), crc32Name)
			Expect(ask(r, crc32Name)).To(BeZero(), "before any Read")
			buf := make([]byte, len(data))
			_, err := io.ReadFull(r, buf[:len(fakeLine)])
			Expect(err).NotTo(HaveOccurred())
			Expect(ask(r, crc32Name)).To(BeZero(), "mid-body, after a chunk that reads as a trailer line")
			_, err = io.ReadFull(r, buf[len(fakeLine):])
			Expect(err).NotTo(HaveOccurred())
			Expect(string(buf)).To(Equal(data))
			Expect(ask(r, crc32Name)).To(BeZero(), "every data byte delivered, before io.EOF")
			expectEOF(r)
			Expect(ask(r, crc32Name)).To(Equal(helloCRC), "the section's value, not the data's")
		},
		Entry("the signed-trailer payload", trailerSignedClass),
		Entry("the unsigned-trailer payload", unsignedClass),
	)

	// atBound returns a stream of "hello" whose trailer count, from the CRLF
	// that ends the data through the closing CRLF, is total, with the CRC32
	// trailer's line the section's last.
	atBound := func(ctx context.Context, class payloadClass, line string, total int) []byte {
		stream := helloWith(ctx, class, "", crc32Canon)
		dataEnd := dataIndex(stream, "hello") + len("hello")
		// The CRLF that ends the data and the final chunk line.
		head := len("\r\n") + bytes.Index(stream[dataEnd+len("\r\n"):], []byte("\r\n")) + len("\r\n")
		sigLine := string(stream[dataEnd+head : len(stream)-len("\r\n")])
		pad := total - head - len("x:\r\n") - len(sigLine) - len(line) - len("\r\n")
		stream = append(stream[:dataEnd+head:dataEnd+head], "x:"+strings.Repeat("A", pad)+"\r\n"+sigLine+line+"\r\n"...)
		Expect(len(stream) - dataEnd).To(Equal(total))
		return stream
	}

	DescribeTable("bounds the section at 1 KiB",
		func(ctx SpecContext, class payloadClass, line string, total int, want trailerAnswer, wantErr error) {
			r := chunkedFor(bytes.NewReader(atBound(ctx, class, line, total)), class, 5, crc32Name)
			got, err := io.ReadAll(r)
			Expect(string(got)).To(Equal("hello"))
			if wantErr == nil {
				Expect(err).NotTo(HaveOccurred())
			} else {
				Expect(err).To(MatchError(wantErr))
			}
			Expect(ask(r, crc32Name)).To(Equal(want))
		},
		Entry("keeping a signed value whose line ends the section at the bound", trailerSignedClass, crc32Line, 1024, helloCRC, nil),
		Entry("keeping an unsigned value whose line ends the section at the bound", unsignedClass, crc32Line, 1024, helloCRC, nil),
		Entry("answering a signed section one byte past it with LimitExceeded and nothing offered",
			trailerSignedClass, crc32Line, 1025, trailerAnswer{}, op.ErrLimitExceeded),
		Entry("answering an unsigned section one byte past it with LimitExceeded and nothing offered",
			unsignedClass, crc32Line, 1025, trailerAnswer{}, op.ErrLimitExceeded),
		Entry("keeping a signed value whose line ends in LF CRLF at the bound", trailerSignedClass, crc32LFLine, 1024, helloCRC, nil),
		Entry("keeping an unsigned value whose line ends in LF CRLF at the bound", unsignedClass, crc32LFLine, 1024, helloCRC, nil),
		Entry("counting the LF of a signed section one byte past it", trailerSignedClass, crc32LFLine, 1025, trailerAnswer{}, op.ErrLimitExceeded),
		Entry("counting the LF of an unsigned section one byte past it", unsignedClass, crc32LFLine, 1025, trailerAnswer{}, op.ErrLimitExceeded),
	)

	DescribeTable("offers nothing when the trailer signature fails, which stays SignatureDoesNotMatch",
		func(ctx SpecContext, sigLine func(final string) string) {
			stream, sigs := signedChunks(ctx, []byte("hello"), 5, streamSeed)
			r := chunkedFor(bytes.NewReader(withTrailer(stream, crc32Line+sigLine(sigs[len(sigs)-1])+"\r\n")), trailerSignedClass, 5, crc32Name)
			got, err := io.ReadAll(r)
			Expect(string(got)).To(Equal("hello"))
			Expect(err).To(MatchError(op.ErrSignatureDoesNotMatch))
			Expect(ask(r, crc32Name)).To(BeZero())
			_, err = r.Read(make([]byte, 1))
			Expect(err).To(MatchError(op.ErrSignatureDoesNotMatch), "sticky")
			Expect(ask(r, crc32Name)).To(BeZero(), "after the sticky error")
		},
		Entry("a signature over another value", func(final string) string {
			return "x-amz-trailer-signature:" + trailerSig(final, crc32Name+":AAAAAA==\n") + "\r\n"
		}),
		Entry("a wrong signature", func(string) string { return "x-amz-trailer-signature:" + zeroSig + "\r\n" }),
		Entry("no signature line", func(string) string { return "" }),
	)

	DescribeTable("offers nothing for a payload that fails before its section is checked",
		func(ctx SpecContext, body func(context.Context) io.Reader, class payloadClass, wantErr error) {
			r := chunkedFor(body(ctx), class, 5, crc32Name)
			_, err := io.ReadAll(r)
			Expect(err).To(MatchError(wantErr))
			Expect(ask(r, crc32Name)).To(BeZero())
		},
		Entry("a last data chunk that fails its signature", func(ctx context.Context) io.Reader {
			stream := helloWith(ctx, trailerSignedClass, crc32Line, crc32Canon)
			stream[dataIndex(stream, "hello")] = 'j'
			return bytes.NewReader(stream)
		}, trailerSignedClass, op.ErrContentSHA256Mismatch),
		Entry("a malformed final chunk line", func(context.Context) io.Reader {
			return strings.NewReader("5\r\nhello\r\n0x\r\n" + crc32Line + "\r\n")
		}, unsignedClass, op.ErrInvalidArgument),
		Entry("a body that fails after the trailer line, inside the section", func(context.Context) io.Reader {
			stream := unsignedWith("hello", 5, crc32Line)
			return io.MultiReader(bytes.NewReader(stream[:len(stream)-len("\r\n")]), iotest.ErrReader(io.ErrUnexpectedEOF))
		}, unsignedClass, io.ErrUnexpectedEOF),
	)

	DescribeTable("answers not found for a listed name with no line of its own in the section",
		func(ctx SpecContext, stream func(context.Context) []byte, class payloadClass, listed string) {
			r := chunkedFor(bytes.NewReader(stream(ctx)), class, 5, listed)
			readHello(r)
			Expect(ask(r, crc32Name)).To(BeZero())
		},
		Entry("a signed section without it", func(ctx context.Context) []byte {
			return helloWith(ctx, trailerSignedClass, "", "")
		}, trailerSignedClass, crc32Name),
		Entry("an unsigned section without it", func(ctx context.Context) []byte {
			return helloWith(ctx, unsignedClass, "", "")
		}, unsignedClass, crc32Name),
		Entry("its line cut off by the end of the body, before its CRLF", func(context.Context) []byte {
			return []byte("5\r\nhello\r\n0\r\n" + crc32Name + ":" + helloCRC32)
		}, unsignedClass, crc32Name),
		Entry("a section after chunks that run past the decoded length, which is never read", func(context.Context) []byte {
			return unsignedWith("hello world", 11, crc32Line)
		}, unsignedClass, crc32Name),
		Entry("its line, when x-amz-trailer lists another name", func(ctx context.Context) []byte {
			return helloWith(ctx, unsignedClass, crc32Line, "")
		}, unsignedClass, "x-amz-checksum-sha256"),
		Entry("its line, when x-amz-trailer is absent", func(ctx context.Context) []byte {
			return helloWith(ctx, unsignedClass, crc32Line, "")
		}, unsignedClass, ""),
	)

	It("never offers the trailer signature's line as a trailer, even when x-amz-trailer lists its name", func(ctx SpecContext) {
		r := chunkedFor(bytes.NewReader(helloWith(ctx, trailerSignedClass, "", "")), trailerSignedClass, 5, trailerSignatureHeader)
		readHello(r)
		Expect(ask(r, trailerSignatureHeader)).To(BeZero())
	})

	DescribeTable("takes the value of the first line that bears exactly the listed name, untrimmed",
		func(ctx SpecContext, class payloadClass, lines, canonical string, want trailerAnswer) {
			r := chunkedFor(bytes.NewReader(helloWith(ctx, class, lines, canonical)), class, 5, crc32Name)
			readHello(r)
			Expect(ask(r, crc32Name)).To(Equal(want))
		},
		Entry("the first of repeated lines, the one the trailer signature covers", trailerSignedClass,
			crc32Line+fakeLine, crc32Canon, helloCRC),
		Entry("the first of repeated unsigned lines", unsignedClass, crc32Line+fakeLine, "", helloCRC),
		Entry("the whole value after the first colon, blanks and colons kept", unsignedClass,
			crc32Name+": Nh:Cmhg== \r\n", "", trailerAnswer{" Nh:Cmhg== ", true}),
		Entry("an empty value", unsignedClass, crc32Name+":\r\n", "", trailerAnswer{"", true}),
		Entry("past a longer name, a name that ends in it and a line without a colon", unsignedClass,
			crc32Name+"c:AAAAAA==\r\nx"+fakeLine+crc32Name+" AAAAAA==\r\n"+crc32Line, "", helloCRC),
		Entry("past a line whose value holds the name", unsignedClass, "x-amz-meta-a:"+fakeLine+crc32Line, "", helloCRC),
	)

	DescribeTable("looks a name up in any ASCII case, the first listed name with a line answering",
		func(listed, lines, name string, want trailerAnswer) {
			r := chunkedFor(bytes.NewReader(unsignedWith("hello", 5, lines)), unsignedClass, 5, listed)
			readHello(r)
			Expect(ask(r, name)).To(Equal(want))
		},
		Entry("a name listed in mixed case", "X-Amz-Checksum-CRC32", "X-Amz-Checksum-CRC32:"+helloCRC32+"\r\n", crc32Name, helloCRC),
		Entry("a name asked in upper case", crc32Name, crc32Line, "X-AMZ-CHECKSUM-CRC32", helloCRC),
		Entry("two listed spellings, the first listed answering whatever the line order", crc32Name+",X-Amz-Checksum-CRC32",
			"X-Amz-Checksum-CRC32:AAAAAA==\r\n"+crc32Line, crc32Name, helloCRC),
		Entry("two listed spellings, the second answering when the first has no line", crc32Name+",X-Amz-Checksum-CRC32",
			"X-Amz-Checksum-CRC32:AAAAAA==\r\n", crc32Name, trailerAnswer{"AAAAAA==", true}),
		Entry("not across a Unicode case fold", "x-amz-chec\u212asum-crc32", "x-amz-chec\u212asum-crc32:"+helloCRC32+"\r\n",
			crc32Name, trailerAnswer{}),
		Entry("not across '-' and '_'", "x_amz_checksum_crc32", "x_amz_checksum_crc32:"+helloCRC32+"\r\n", crc32Name, trailerAnswer{}),
		Entry("not for an empty name, which no part of x-amz-trailer yields", crc32Name+",", ":"+helloCRC32+"\r\n", "", trailerAnswer{}),
	)

	// Every line here is sent under a trailer signature over crc32Canon, the
	// bytes a client signs whichever way it ends the line. A signed payload
	// whose value is another is refused, and an unsigned one keeps that value,
	// which no checksum equals.
	DescribeTable("ends a listed trailer's line at CRLF or at one LF and the CRLF",
		func(ctx SpecContext, line, value string) {
			signed := chunkedFor(bytes.NewReader(signedWith(ctx, "hello", 5, line, crc32Canon)), trailerSignedClass, 5, crc32Name)
			got, err := io.ReadAll(signed)
			Expect(string(got)).To(Equal("hello"))
			if value == helloCRC32 {
				Expect(err).NotTo(HaveOccurred(), "signed")
				Expect(ask(signed, crc32Name)).To(Equal(helloCRC), "signed")
			} else {
				Expect(err).To(MatchError(op.ErrSignatureDoesNotMatch), "signed")
				Expect(ask(signed, crc32Name)).To(BeZero(), "signed")
			}

			unsigned := chunkedFor(bytes.NewReader(unsignedWith("hello", 5, line)), unsignedClass, 5, crc32Name)
			readHello(unsigned)
			Expect(ask(unsigned, crc32Name)).To(Equal(trailerAnswer{value, true}), "unsigned")
		},
		Entry("CRLF", crc32Line, helloCRC32),
		Entry("LF CRLF", crc32LFLine, helloCRC32),
		Entry("two LFs and CRLF, one of them the value's", crc32Name+":"+helloCRC32+"\n\n\r\n", helloCRC32+"\n"),
		Entry("LF, a space and CRLF, all but the CRLF the value's", crc32Name+":"+helloCRC32+"\n \r\n", helloCRC32+"\n "),
		Entry("a space, LF and CRLF, the space the value's", crc32Name+":"+helloCRC32+" \n\r\n", helloCRC32+" "),
		Entry("LF, CR and CRLF, all but the CRLF the value's", crc32Name+":"+helloCRC32+"\n\r\r\n", helloCRC32+"\n\r"),
		Entry("LF alone, the next line the value's too", crc32Name+":"+helloCRC32+"\nx-amz-meta-a:b\r\n", helloCRC32+"\nx-amz-meta-a:b"),
		Entry("LF CRLF after an LF inside the value", crc32Name+":"+helloCRC32+"\nx-amz-meta-a:b\n\r\n", helloCRC32+"\nx-amz-meta-a:b"),
		Entry("LF CRLF of the second of repeated lines", crc32Line+crc32Name+":AAAAAA==\n\r\n", helloCRC32),
		Entry("LF CRLF of the first of repeated lines", crc32LFLine+fakeLine, helloCRC32),
		Entry("LF CRLF of a first line with another value", crc32Name+":AAAAAA==\n\r\n"+crc32Line, "AAAAAA=="),
	)

	It("keeps an empty value whose line ends in LF CRLF, and signs it as empty", func(ctx SpecContext) {
		for _, class := range []payloadClass{trailerSignedClass, unsignedClass} {
			r := chunkedFor(bytes.NewReader(helloWith(ctx, class, crc32Name+":\n\r\n", crc32Name+":\n")), class, 5, crc32Name)
			readHello(r)
			Expect(ask(r, crc32Name)).To(Equal(trailerAnswer{"", true}))
		}
	})

	It("keeps the value a trailer signature covers, down to an LF of its own", func(ctx SpecContext) {
		r := chunkedFor(bytes.NewReader(signedWith(ctx, "hello", 5, crc32Name+":"+helloCRC32+"\n\n\r\n", crc32Name+":"+helloCRC32+"\n\n")), trailerSignedClass, 5, crc32Name)
		readHello(r)
		Expect(ask(r, crc32Name)).To(Equal(trailerAnswer{helloCRC32 + "\n", true}))
	})

	DescribeTable("takes no LF from a trailer's name, which is then not the listed one",
		func(ctx SpecContext, line string) {
			for _, class := range []payloadClass{trailerSignedClass, unsignedClass} {
				r := chunkedFor(bytes.NewReader(helloWith(ctx, class, line, "")), class, 5, crc32Name)
				readHello(r)
				Expect(ask(r, crc32Name)).To(BeZero())
			}
		},
		Entry("before the name", "\n"+crc32Line),
		Entry("after the name", crc32Name+"\n:"+helloCRC32+"\r\n"),
	)

	It("offers no trailer a listed trailer's value holds after an LF", func(ctx SpecContext) {
		line := "x-amz-meta-a:b\n" + crc32LFLine
		for _, class := range []payloadClass{trailerSignedClass, unsignedClass} {
			r := chunkedFor(bytes.NewReader(helloWith(ctx, class, line, "x-amz-meta-a:b\n"+crc32Canon)), class, 5, "x-amz-meta-a,"+crc32Name)
			readHello(r)
			Expect(ask(r, crc32Name)).To(BeZero())
			Expect(ask(r, "x-amz-meta-a")).To(Equal(trailerAnswer{"b\n" + crc32Name + ":" + helloCRC32, true}))
		}
	})

	It("signs one LF for each of two lines, however each ends", func(ctx SpecContext) {
		const sha1, value = "x-amz-checksum-sha1", "qvTGHdzF6KLavt4PO0gs2a6pQ00="
		for _, ends := range [][2]string{{"\r\n", "\r\n"}, {"\n\r\n", "\r\n"}, {"\r\n", "\n\r\n"}, {"\n\r\n", "\n\r\n"}} {
			lines := sha1 + ":" + value + ends[0] + crc32Name + ":" + helloCRC32 + ends[1]
			r := chunkedFor(bytes.NewReader(signedWith(ctx, "hello", 5, lines, crc32Canon+sha1+":"+value+"\n")), trailerSignedClass, 5, sha1+","+crc32Name)
			readHello(r)
			Expect(ask(r, crc32Name)).To(Equal(helloCRC), "%q", ends)
			Expect(ask(r, sha1)).To(Equal(trailerAnswer{value, true}), "%q", ends)
		}
	})

	DescribeTable("refuses a trailer signature over other bytes than one LF after the value",
		func(ctx SpecContext, end string) {
			for _, line := range []string{crc32Line, crc32LFLine} {
				r := chunkedFor(bytes.NewReader(signedWith(ctx, "hello", 5, line, crc32Name+":"+helloCRC32+end)), trailerSignedClass, 5, crc32Name)
				_, err := io.ReadAll(r)
				Expect(err).To(MatchError(op.ErrSignatureDoesNotMatch), "%q", line)
				Expect(ask(r, crc32Name)).To(BeZero(), "%q", line)
			}
		},
		Entry("none", ""),
		Entry("two LFs", "\n\n"),
		Entry("CRLF", "\r\n"),
		Entry("LF CRLF, the line as sent", "\n\r\n"),
	)

	DescribeTable("takes no LF before the CRLF of any other line",
		func(ctx SpecContext, class payloadClass, before, after string, want error) {
			stream := string(helloWith(ctx, class, crc32Line, crc32Canon))
			at := strings.LastIndex(stream, before)
			Expect(at).To(BeNumerically(">=", 0))
			end := at + strings.Index(stream[at:], "\r\n")
			Expect(stream[end:]).To(HavePrefix(after))
			r := chunkedFor(strings.NewReader(stream[:end]+"\n"+stream[end:]), class, 5, crc32Name)
			_, err := io.ReadAll(r)
			Expect(err).To(MatchError(want))
			Expect(ask(r, crc32Name)).To(BeZero())
		},
		Entry("the trailer signature's", trailerSignedClass, "x-amz-trailer-signature:", "\r\n\r\n", op.ErrSignatureDoesNotMatch),
		Entry("the signed final chunk's", trailerSignedClass, "0"+chunkSigPrefix, "\r\n"+crc32Name, op.ErrInvalidArgument),
		Entry("the unsigned final chunk's", unsignedClass, "0\r\n", "\r\n"+crc32Name, op.ErrInvalidArgument),
		Entry("a signed data chunk's", trailerSignedClass, "5"+chunkSigPrefix, "\r\nhello", op.ErrInvalidArgument),
		Entry("an unsigned data chunk's", unsignedClass, "5\r\n", "\r\nhello", op.ErrInvalidArgument),
	)
})

// Sections and signatures others published or sent, none of them computed by
// this suite.
var _ = Describe("chunkedReader, trailer vectors", func() {
	const (
		crc32c = "x-amz-checksum-crc32c"
		// amazonSecret is the secret key of Amazon's examples.
		amazonSecret = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
	)

	// Amazon's SDK for Java holds this stream and its signatures
	// (https://github.com/aws/aws-sdk-java-v2/blob/2.41.0/core/http-auth-aws/src/test/java/software/amazon/awssdk/http/auth/aws/internal/signer/chunkedencoding/ChunkedEncodedInputStreamTest.java#L254-L275),
	// its trailer's line ending in CRLF.
	DescribeTable("reads the stream of Amazon's SDK for Java under its own signatures",
		func(end string) {
			payload := strings.Repeat("a", 65536+1024)
			stream := "10000;chunk-signature=b474d8862b1487a5145d686f57f013e54db672cee1c953b3010fb58501ef5aa2\r\n" + payload[:65536] +
				"\r\n400;chunk-signature=1c1344b170168f8e65b41376b44b20fe354e373826ccbbe2c1d40a8cae51e5c7\r\n" + payload[65536:] +
				"\r\n0;chunk-signature=2ca2aba2005185cf7159c6277faf83795951dd77a3a99e6e65d5c9f85863f992\r\n" +
				"x-amz-checksum-crc32c:wdBDMA==" + end +
				"x-amz-trailer-signature:ce306fa4cdf73aa89071b78358f0d22ea79c43117314c8ed68017f7d6f91048e\r\n\r\n"
			r := newChunkedReader(strings.NewReader(stream), chunkedParams{
				date: streamDate, scope: streamScope, signingKey: signingKeyV4(amazonSecret, streamScope),
				seedSignature: "106e2a8a18243abcf37539882f36619c00e2dfc72633413f02d3b74544bfeb8e",
				class:         trailerSignedClass, trailerNames: []string{crc32c}, decoded: new(uint64(len(payload))),
			})
			got, err := io.ReadAll(r)
			Expect(err).NotTo(HaveOccurred())
			Expect(sha256.Sum256(got)).To(Equal(sha256.Sum256([]byte(payload))), "the payload")
			Expect(ask(r, crc32c)).To(Equal(trailerAnswer{"wdBDMA==", true}))
		},
		Entry("its line ending in CRLF, as sent there", "\r\n"),
		Entry("its line ending in LF CRLF", "\n\r\n"),
	)

	DescribeTable("takes a published trailer signature over a line sent either way",
		func(secret, date, final, value, sig string) {
			scope := date[:8] + "/us-east-1/s3/aws4_request"
			for _, end := range []string{"\r\n", "\n\r\n"} {
				r := newChunkedReader(strings.NewReader(""), chunkedParams{
					date: date, scope: scope, signingKey: signingKeyV4(secret, scope),
					class: trailerSignedClass, trailerNames: []string{crc32c},
				})
				got, err := r.trailers([]byte(crc32c+":"+value+end+"x-amz-trailer-signature:"+sig+"\r\n\r\n"), final)
				Expect(err).NotTo(HaveOccurred(), "%q", end)
				Expect(got).To(Equal(map[string]string{crc32c: value}), "%q", end)
			}
		},
		// https://github.com/minio/minio-go/blob/v7.4.1/pkg/signer/request-signature-streaming_test.go#L94-L107
		// copies it from Amazon's page on trailers.
		Entry("Amazon's example, as minio-go's test copies it", amazonSecret, streamDate,
			"e05ab64fe1dfdbf0b5870abbaabdb063c371d4e96f2767e6934d90529c5ae850", "wdBDMA==",
			"41e14ac611e27a8bb3d66c3bad6856f209297767d5dd4fc87d8fa9e422e03faf"),
		Entry("a PutObject captured from minio-go v7.4.1", "SK", "20261223T230850Z",
			"4093d1133999342ab7c79459e223c1b926a5c5e7cdc5b5e8c0356bc21365d262", "KAwGng==",
			"b223f7448374ea6355c6836a0a3218c897843130502cf6394c479337df8687f3"),
	)

	It("reads the unsigned body captured from minio-go v7.4.1", func() {
		r := chunkedFor(strings.NewReader("a\r\n0123456789\r\n0\r\nx-amz-checksum-crc32c:KAwGng==\n\r\n\r\n"), unsignedClass, 10, crc32c)
		got, err := io.ReadAll(r)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(got)).To(Equal("0123456789"))
		Expect(ask(r, crc32c)).To(Equal(trailerAnswer{"KAwGng==", true}))
	})
})
