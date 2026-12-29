package radosclient_test

import (
	"encoding/base64"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// The rjenkins vectors were printed by ceph_str_hash_rjenkins compiled from
// https://github.com/ceph/ceph/blob/v19.2.6/src/common/ceph_hash.cc#L22-L78,
// identical at v19.2.6 and v20.2.4.
var _ = Describe("list tokens", func() {
	DescribeTable("RJenkins matches ceph_str_hash_rjenkins",
		func(in string, want uint32) { Expect(radosclient.RJenkins([]byte(in))).To(Equal(want)) },
		Entry("empty", "", uint32(3175731469)),
		Entry("a", "a", uint32(703514648)),
		Entry("plain", "plain", uint32(2467236041)),
		Entry("alice", "alice", uint32(1882812382)),
		Entry("tenant$bob", "tenant$bob", uint32(3423182699)),
		Entry("instance oid", ".bucket.meta.plain:zone.4155.1", uint32(3442924146)),
		Entry("11 bytes", "0123456789a", uint32(2430042782)),
		Entry("12 bytes", "0123456789ab", uint32(2465405648)),
		Entry("13 bytes", "0123456789abc", uint32(2294398249)),
		Entry("26 bytes", "0123456789abcdefghijklmnop", uint32(3493940311)),
		Entry("bytes past 0x7f, which the C reads unsigned", "\xff\xfe\x80", uint32(239340333)),
		Entry("users.uid", "users.uid", uint32(3965031260)),
		Entry("admin", "admin", uint32(2364429183)),
		Entry("a namespaced key", "ns\x1fplain", uint32(3667301547)),
	)

	It("hashes a namespaced object as pg_pool_t::hash_key does", func() {
		Expect(radosclient.PlacementHash("ns", "plain")).To(Equal(uint32(3667301547)))
		Expect(radosclient.PlacementHash("", "plain")).To(Equal(radosclient.RJenkins([]byte("plain"))))
	})

	raw := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }

	It("keeps the token of an object without a locator what it was before locators were in it", func() {
		Expect(radosclient.EncodeListToken("tenant/plain", "")).To(Equal("MTp0ZW5hbnQvcGxhaW4"))
		Expect(radosclient.EncodeListToken("2:\x01ab", "")).To(Equal(raw("1:2:\x01ab")))
		oid, locator, err := radosclient.DecodeListToken("MTp0ZW5hbnQvcGxhaW4")
		Expect(err).NotTo(HaveOccurred())
		Expect([]string{oid, locator}).To(Equal([]string{"tenant/plain", ""}))
	})

	It("reads back every name and locator, and gives no two pairs one token", func() {
		every := make([]byte, 256)
		for i := range every {
			every[i] = byte(i)
		}
		parts := []string{
			"a", "ab", "b", "ba", "1:", "2:", "2:\x01a", "\x00", "\x00a", "\x01", "\x01a", "\xff", "\x80\x01", "/", "+=", "\n", "é",
			string(every), strings.Repeat("l", 127), strings.Repeat("l", 128), strings.Repeat("l", 20000),
		}
		seen := map[string][2]string{}
		for _, oid := range parts {
			for _, locator := range append(parts, "") {
				tok := radosclient.EncodeListToken(oid, locator)
				Expect(tok).To(MatchRegexp(`^[-_0-9A-Za-z]+$`))
				Expect(seen).NotTo(HaveKey(tok))
				seen[tok] = [2]string{oid, locator}
				gotOID, gotLocator, err := radosclient.DecodeListToken(tok)
				Expect(err).NotTo(HaveOccurred())
				Expect([2]string{gotOID, gotLocator}).To(Equal(seen[tok]))
			}
		}
	})

	DescribeTable("refuses a token no listing gave out", func(token string) {
		_, _, err := radosclient.DecodeListToken(token)
		Expect(err).To(MatchError(radosclient.ErrBadOp))
	},
		Entry("none", ""),
		Entry("a librados cursor", "3:b55a9110:root::bu_9:head"),
		Entry("no object, which no listing delivers", raw("1:")),
		Entry("another version", raw("3:\x01ab")),
		Entry("no version", raw("ab")),
		Entry("a locator without its length", raw("2:")),
		Entry("a length and nothing more", raw("2:x")),
		Entry("a length without its end", raw("2:\x80")),
		Entry("a length past what is left", raw("2:\x03ab")),
		Entry("a length past what an int holds", raw("2:\xff\xff\xff\xff\xff\xff\xff\xff\xff\x01ab")),
		Entry("a length past 64 bits", raw("2:\xff\xff\xff\xff\xff\xff\xff\xff\xff\x02ab")),
		Entry("a length in more bytes than it takes", raw("2:\x81\x00ab")),
		Entry("an empty locator, which reads as none", raw("2:\x00ab")),
		Entry("a locator and no name", raw("2:\x02ab")),
	)

	It("orders entries as hobject_t does: by bit-reversed hash, then by locator, then by name", func() {
		after := func(h uint32, key, oid string, lastHash uint32, lastKey, lastOID string) bool {
			return radosclient.ListPos{Hash: h, Key: key, OID: oid}.After(radosclient.ListPos{Hash: lastHash, Key: lastKey, OID: lastOID})
		}
		Expect(after(5, "b", "b", 5, "a", "a")).To(BeTrue())
		Expect(after(5, "a", "a", 5, "a", "a")).To(BeFalse())
		Expect(after(5, "0", "0", 5, "a", "a")).To(BeFalse())
		Expect(after(3, "0", "0", 5, "a", "a")).To(BeTrue(), "3 reverses to 0xc0000000, past 5's 0xa0000000")
		Expect(after(6, "z", "z", 5, "a", "a")).To(BeFalse(), "6 reverses to 0x60000000, before 5's 0xa0000000")
		Expect(after(1, "a", "a", 0x80000000, "z", "z")).To(BeTrue(), "the low bit is the most significant")
		Expect(after(0x80000000, "z", "z", 1, "a", "a")).To(BeFalse())
		Expect(after(5, "b", "a", 5, "a", "b")).To(BeTrue(), "the locator before the name")
		Expect(after(5, "a", "b", 5, "a", "a")).To(BeTrue(), "the name under one locator")
	})

	It("places an object by its locator, and by its name without one", func() {
		Expect(radosclient.NewListPos("ns", "x", "plain")).To(Equal(radosclient.ListPos{Hash: 3667301547, Key: "plain", OID: "x"}))
		Expect(radosclient.NewListPos("ns", "plain", "")).To(Equal(radosclient.ListPos{Hash: 3667301547, Key: "plain", OID: "plain"}))
	})
})
