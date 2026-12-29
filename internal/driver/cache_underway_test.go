package driver

import (
	"math/rand/v2"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
)

// versioned is a record at version ver of tag, whose data is the version.
func versioned(tag string, ver uint64) cacheInfo {
	return cacheInfo{
		flags: meta.CacheFlagData | meta.CacheFlagObjVersion, data: []byte(strconv.FormatUint(ver, 10)),
		version: meta.ObjVersion{Ver: ver, Tag: tag},
	}
}

// unversioned is versioned as a read without a version tracker returns it.
func unversioned(ver uint64) cacheInfo {
	i := versioned("", ver)
	i.flags, i.version = meta.CacheFlagData, meta.ObjVersion{}
	return i
}

// noRecord is what a read that found no record returns.
func noRecord() cacheInfo { return cacheInfo{status: -int32(syscall.ENOENT)} }

var _ = Describe("what the metadata cache keeps of the operations under way", func() {
	const name, other = "zone.rgw.meta+root+plain", "zone.rgw.meta+root+other"
	var c *objectCache
	BeforeEach(func() {
		c = newObjectCache(100, 0, meta.Pool{}, time.Now)
		c.setEnabled(true)
	})
	// held is the data of name's entry, "" for none and "404" for a negative one.
	held := func() string {
		c.mu.RLock()
		defer c.mu.RUnlock()
		switch e := c.entries[name]; {
		case e == nil:
			return ""
		case e.info.status < 0:
			return "404"
		default:
			return string(e.info.data)
		}
	}

	for what, invalidate := range map[string]func(){
		"a notify": func() {
			c.onNotify(meta.CacheNotifyInfo{Op: meta.CacheUpdateObj, Obj: meta.RawObj{Pool: meta.ParsePool("zone.rgw.meta:root"), OID: "plain"}})
		},
		"a drop by name":       func() { c.invalidateRemove(name) },
		"the cache's switches": func() { c.setEnabled(false); c.setEnabled(true) },
	} {
		for found, read := range map[string]cacheInfo{"record": unversioned(1), "absence": noRecord()} {
			It("keeps no read's "+found+" that "+what+" crossed, whether there was an entry or not", func() {
				for _, entry := range []bool{false, true} {
					o := c.begin(name)
					if entry {
						c.store(name, unversioned(1))
					}
					invalidate()
					c.keep(o, read)
					c.end(o)
					Expect(held()).To(BeEmpty())
				}
				c.store(name, unversioned(2))
				Expect(held()).To(Equal("2"), "a read sent afterwards")
			})
		}
	}

	It("keeps no read sent while it was off", func() {
		c.setEnabled(false)
		o := c.begin(name)
		c.setEnabled(true)
		c.keep(o, unversioned(1))
		c.end(o)
		Expect(held()).To(BeEmpty())
	})

	It("forgets an invalidation only with the last operation it concerns", func() {
		first, second := c.begin(name), c.begin(name)
		c.end(first)
		c.invalidateRemove(name)
		c.keep(second, unversioned(1))
		c.end(second)
		Expect(held()).To(BeEmpty())

		first, second = c.begin(name), c.begin(name)
		c.invalidateRemove(name)
		c.end(first)
		late := c.begin(name)
		c.keep(second, unversioned(1))
		c.end(second)
		Expect(held()).To(BeEmpty())
		c.keep(late, unversioned(2))
		Expect(held()).To(Equal("2"))
		c.end(late)
		Expect(c.underWay).To(BeEmpty())
	})

	It("lets an invalidation of one record keep no other's read out", func() {
		o := c.begin(name)
		c.invalidateRemove(other)
		c.keep(o, unversioned(1))
		c.end(o)
		Expect(held()).To(Equal("1"))
	})

	It("remembers no invalidation of a record that is neither read nor written", func() {
		for i := range 100 {
			c.invalidateRemove(strconv.Itoa(i))
		}
		Expect(c.underWay).To(BeEmpty())
	})

	It("counts an own write from its put, against a read and another write under way", func() {
		read, first, second := c.begin(name), c.begin(name), c.begin(name)
		c.wrote(first, unversioned(2))
		c.end(first)
		Expect(held()).To(Equal("2"))
		c.keep(read, unversioned(1))
		c.end(read)
		Expect(held()).To(Equal("2"))
		c.wrote(second, unversioned(1))
		c.end(second)
		Expect(held()).To(BeEmpty(), "either of the two may be the later")
		Expect(c.underWay).To(BeEmpty())
	})

	It("drops the entry for a write begun while it was off, and merges an attr change into one that stands", func() {
		c.setEnabled(false)
		o := c.begin(name)
		c.setEnabled(true)
		c.store(name, unversioned(1))
		c.wrote(o, unversioned(2))
		c.end(o)
		Expect(held()).To(BeEmpty())

		c.store(name, unversioned(1))
		o = c.begin(name)
		c.wrote(o, cacheInfo{flags: meta.CacheFlagModifyXattrs, xattrs: map[string][]byte{"a": {1}}})
		c.end(o)
		Expect(held()).To(Equal("1"))
		Expect(c.entries[name].info.xattrs).To(HaveKey("a"))
	})

	It("holds neither of two versions of a tag once the older is put after the newer, a read's or an own write's", func() {
		for _, put := range []func(o *cacheOp){
			func(o *cacheOp) { c.keep(o, versioned("a", 1)) },
			func(o *cacheOp) { c.wrote(o, versioned("a", 1)) },
			func(o *cacheOp) {
				c.wrote(o, cacheInfo{flags: meta.CacheFlagModifyXattrs | meta.CacheFlagObjVersion, version: meta.ObjVersion{Ver: 1, Tag: "a"}})
			},
		} {
			c.store(name, versioned("a", 2))
			o := c.begin(name)
			put(o)
			c.end(o)
			Expect(held()).To(BeEmpty())
			Expect(c.lru.len).To(BeZero())
		}
	})

	// Two reads are sent before the record's version 1557 lands, one after it.
	// Its invalidation comes last of all.
	for what, erase := range map[string]func(older *cacheOp){
		"the first older one takes it": func(older *cacheOp) { c.keep(older, versioned("tag", 1556)) },
		"the cache evicts it": func(*cacheOp) {
			c.limit = 1
			c.store(other, unversioned(1))
			c.store(other+"2", unversioned(1))
		},
		"it expires": func(*cacheOp) {
			c.expiry = time.Minute
			c.now = func() time.Time { return time.Now().Add(time.Hour) }
			Expect(c.get(name, 0)).Error().To(MatchError(errCacheMiss))
		},
	} {
		It("holds no older version of a record once it held the newer, when "+what, func() {
			first, second, third := c.begin(name), c.begin(name), c.begin(name)
			c.keep(third, versioned("tag", 1557))
			c.end(third)
			Expect(held()).To(Equal("1557"))
			erase(first)
			c.end(first)
			Expect(held()).To(BeEmpty())
			c.keep(second, versioned("tag", 1556))
			c.end(second)
			Expect(held()).To(BeEmpty())
			c.store(name, versioned("tag", 1557))
			Expect(held()).To(Equal("1557"), "a read sent afterwards")
		})
	}

	It("holds no older version of a record once an own write that a notify crossed took the newer", func() {
		write := c.begin(name)
		c.invalidateRemove(name)
		older, newer := c.begin(name), c.begin(name)
		c.keep(newer, versioned("tag", 1557))
		c.end(newer)
		Expect(held()).To(Equal("1557"))
		c.wrote(write, versioned("tag", 1555))
		c.end(write)
		Expect(held()).To(BeEmpty())
		c.keep(older, versioned("tag", 1556))
		c.end(older)
		Expect(held()).To(BeEmpty())
	})

	It("lets an entry's eviction keep no other record's read out", func() {
		c.limit = 1
		c.store(name, unversioned(1))
		c.store(other, unversioned(1))
		o := c.begin(other + "2")
		c.keep(o, unversioned(2))
		c.end(o)
		Expect(held()).To(BeEmpty(), "evicted")
		Expect(c.entries).To(HaveKey(other + "2"))
	})

	It("replaces a record by one of the same version, of another tag or without a version", func() {
		c.store(name, versioned("a", 2))
		same := versioned("a", 2)
		same.data = []byte("put back")
		c.store(name, same)
		Expect(held()).To(Equal("put back"))
		c.store(name, versioned("b", 1))
		Expect(held()).To(Equal("1"), "the record was made again")
		c.store(name, versioned("b", 2))
		c.store(name, unversioned(1))
		Expect(held()).To(Equal("1"))
		c.store(name, versioned("b", 2))
		c.store(name, noRecord())
		Expect(held()).To(Equal("404"))
	})

	DescribeTable("holds nothing a read sent before the record's last invalidation returned, in any order", func(record func(ver uint64) cacheInfo, monotonic bool) {
		const names, rounds = 3, 4000
		type truth struct {
			sync.Mutex
			ver uint64
		}
		stored := make([]truth, names)
		now := func(i int) uint64 {
			stored[i].Lock()
			defer stored[i].Unlock()
			return stored[i].ver
		}
		// write is a write to RADOS, and its version.
		write := func(i int) uint64 {
			stored[i].Lock()
			defer stored[i].Unlock()
			stored[i].ver++
			return stored[i].ver
		}
		seen := func(i int) (uint64, bool) {
			info, err := c.get(strconv.Itoa(i), meta.CacheFlagData)
			if err != nil {
				return 0, false
			}
			v, err := strconv.ParseUint(string(info.data), 10, 64)
			Expect(err).NotTo(HaveOccurred())
			return v, true
		}
		var wg sync.WaitGroup
		for g := range 8 {
			wg.Go(func() {
				defer GinkgoRecover()
				rng := rand.New(rand.NewPCG(uint64(GinkgoRandomSeed()), uint64(g))) //nolint:gosec // a schedule, not a secret
				var last [names]uint64
				for range rounds {
					i := rng.IntN(names)
					n := strconv.Itoa(i)
					switch rng.IntN(8) {
					case 0: // another gateway's write, and its notify
						v := write(i)
						c.invalidateRemove(n)
						if got, ok := seen(i); ok {
							Expect(got).To(BeNumerically(">=", v))
						}
					case 1: // an own write, whose notify is lost
						o := c.begin(n)
						v := write(i)
						c.wrote(o, record(v))
						c.end(o)
						if got, ok := seen(i); ok {
							Expect(got).To(BeNumerically(">=", v))
						}
					case 2:
						if rng.IntN(50) == 0 {
							c.setEnabled(false)
							c.setEnabled(true)
						}
					default:
						o := c.begin(n)
						v := now(i)
						time.Sleep(time.Duration(rng.IntN(20)) * time.Microsecond)
						c.keep(o, record(v))
						c.end(o)
					}
					if got, ok := seen(i); ok && monotonic {
						Expect(got).To(BeNumerically(">=", last[i]), "an older version of the tag replaced a newer")
						last[i] = got
					}
				}
			})
		}
		wg.Wait()
		for i := range names {
			if got, ok := seen(i); ok {
				Expect(got).To(Equal(now(i)))
			}
		}
		Expect(c.underWay).To(BeEmpty())
	},
		Entry("with versions", func(ver uint64) cacheInfo { return versioned("tag", ver) }, true),
		Entry("without", unversioned, false),
	)
})

func BenchmarkCacheHit(b *testing.B) {
	c := newObjectCache(1000, 0, meta.Pool{}, time.Now)
	c.setEnabled(true)
	o := c.begin("name")
	c.keep(o, versioned("tag", 1))
	c.end(o)
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := c.get("name", meta.CacheFlagData); err != nil {
				b.Error(err)
			}
		}
	})
}

func BenchmarkCacheMiss(b *testing.B) {
	c := newObjectCache(1000, 0, meta.Pool{}, time.Now)
	c.setEnabled(true)
	info := versioned("tag", 1)
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			o := c.begin("name")
			c.keep(o, info)
			c.end(o)
		}
	})
}
