package fuzztest_test

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/denc/fuzztest"
)

// pair is the type the specs' codecs carry: ENCODE_START(2, 1) of a string,
// a u32 that version 2 added, and a time.
type pair struct {
	Name  string
	Count uint32
	When  time.Time
}

func (p pair) Encode(e *denc.Encoder, _ denc.Release) {
	f := e.BeginStruct(2, 1)
	e.String(p.Name)
	e.U32(p.Count)
	e.Time(p.When)
	e.EndStruct(f)
}

func decodePair(d *denc.Decoder) pair {
	h := d.BeginStruct(2)
	p := pair{Name: d.String()}
	if h.Version >= 2 {
		p.Count = d.U32()
	}
	p.When = d.Time()
	d.EndStruct(h)
	return p
}

// encoded is p's encoding.
func encoded(p pair) []byte {
	e := denc.NewEncoder()
	p.Encode(e, denc.Squid)
	return e.Bytes()
}

// sample is the value most specs decode.
func sample() pair { return pair{Name: "a", Count: 7, When: time.Unix(1700000000, 5).UTC()} }

// lossy is a codec whose encoder writes struct version 1, without the count
// its decoder reads.
func lossy() *fuzztest.Codec[pair] {
	return fuzztest.OfFunc("pair", decodePair, func(e *denc.Encoder, p pair, _ denc.Release) {
		f := e.BeginStruct(1, 1)
		e.String(p.Name)
		e.Time(p.When)
		e.EndStruct(f)
	})
}

// drifting is a codec whose encoder writes the count one higher each time,
// as no real type does.
func drifting() *fuzztest.Codec[pair] {
	return fuzztest.OfFunc("pair", decodePair, func(e *denc.Encoder, p pair, r denc.Release) {
		p.Count++
		p.Encode(e, r)
	})
}

var _ = Describe("Codec.Check", func() {
	It("passes a decoder and encoder that agree, on input that decodes and input that does not", func() {
		c := fuzztest.Of("pair", decodePair)
		Expect(c.Check(encoded(sample()), nil)).To(Succeed())
		Expect(c.Check(append(encoded(sample()), 0xFF), nil)).To(Succeed(), "bytes after the value are not read")
		Expect(c.Check(encoded(sample())[:5], nil)).To(Succeed(), "a short buffer is a denc error")
		Expect(c.Check(nil, nil)).To(Succeed())
	})

	It("fails a decode whose error is none of denc's", func() {
		c := fuzztest.Of("pair", func(d *denc.Decoder) pair {
			d.Fail(errors.New("not a denc error"))
			return pair{}
		})
		Expect(c.Check(encoded(sample()), nil)).To(MatchError(ContainSubstring("none of denc's errors")))
	})

	It("fails a decode that depends on the bytes after its value", func() {
		c := fuzztest.Of("pair", func(d *denc.Decoder) pair {
			p := decodePair(d)
			p.Count = uint32(d.Remaining()) //nolint:gosec // a short test buffer
			return p
		})
		Expect(c.Check(append(encoded(sample()), 1, 2, 3), nil)).To(MatchError(ContainSubstring("decodes differently without the bytes after it")))
	})

	It("fails a decode that allocates by a count it did not bound", func() {
		c := fuzztest.Reads("counted", func(d *denc.Decoder) []uint64 {
			return make([]uint64, d.U32())
		})
		Expect(c.Check([]byte{0, 0, 0x20, 0}, nil)).To(MatchError(ContainSubstring("allocated")), "16 MiB for four bytes")
		Expect(c.Check([]byte{4, 0, 0, 0}, nil)).To(Succeed())
	})

	Describe("an encoder that does not write a field its decoder reads", func() {
		It("fails, naming the field", func() {
			Expect(lossy().Check(encoded(sample()), nil)).To(MatchError(ContainSubstring(`differing at ".Count"`)))
		})

		It("passes once the rules name the field as dropped on that release", func() {
			rules := &fuzztest.Rules{Dropped: map[reflect.Type]func(any, denc.Release) []string{
				reflect.TypeFor[pair](): fuzztest.Fields("Count"),
			}}
			Expect(lossy().Check(encoded(sample()), rules)).To(Succeed())
			rules.Dropped[reflect.TypeFor[pair]()] = fuzztest.SquidFields("Count")
			Expect(lossy().Check(encoded(sample()), rules)).To(MatchError(ContainSubstring("on tentacle")), "Squid's drop does not excuse Tentacle's")
		})
	})

	Describe("an encoding that does not decode to a value that encodes the same", func() {
		It("fails", func() {
			Expect(drifting().Check(encoded(sample()), nil)).To(MatchError(ContainSubstring("which decodes and encodes as")))
		})

		It("passes for a value the rules name as unstable", func() {
			rules := &fuzztest.Rules{Unstable: map[reflect.Type]func(any) bool{
				reflect.TypeFor[pair](): func(v any) bool {
					p, ok := v.(pair)
					return ok && p.Count == sample().Count
				},
			}}
			Expect(drifting().Check(encoded(sample()), rules)).To(Succeed())
			other := sample()
			other.Count++
			Expect(drifting().Check(encoded(other), rules)).NotTo(Succeed())
		})
	})

	It("passes a time whose seconds Ceph's 32 bits cannot hold, which decodes back as another", func() {
		// 0xFFFFFFFF seconds and 2e9 nanoseconds carry past 32 bits.
		b := encoded(pair{Name: "a"})
		wide := append(b[:len(b)-8:len(b)-8], 0xFF, 0xFF, 0xFF, 0xFF, 0x00, 0x94, 0x35, 0x77)
		d := denc.NewDecoder(wide)
		Expect(decodePair(d).When.Unix()).To(BeNumerically(">", int64(1)<<32))
		Expect(fuzztest.Of("pair", decodePair).Check(wide, nil)).To(Succeed())
	})

	It("holds a type that is only read to the decode's properties", func() {
		c := fuzztest.Reads("pair", decodePair)
		Expect(c.Check(encoded(sample()), nil)).To(Succeed())
		Expect(c.Zero()).To(BeNil())
	})
})

var _ = Describe("Seeds", func() {
	It("gives each target its zero value's encoding and its goldens, both forms of each", func() {
		dir := GinkgoT().TempDir()
		golden := filepath.Join(dir, "goldens", "pair", "archive")
		Expect(os.MkdirAll(golden, 0o750)).To(Succeed())
		for name, content := range map[string][]byte{"x.bin": {1}, "x.reenc": {2}, "x.json": []byte("{}")} {
			Expect(os.WriteFile(filepath.Join(golden, name), content, 0o600)).To(Succeed())
		}
		seeds, err := fuzztest.Seeds(dir, []fuzztest.Target{
			fuzztest.Of("pair", decodePair),
			fuzztest.Of("other", decodePair),
		})
		Expect(err).NotTo(HaveOccurred())
		zero := encoded(pair{})
		Expect(seeds).To(Equal(map[int][][]byte{0: {zero, {1}, {2}}, 1: {zero}}))
	})
})
