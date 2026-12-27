//go:build integration

package driver_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// locatedUsers is the namespace of the zone's users.
const locatedUsers = "users.uid"

// No gateway writes a metadata object under a locator, so it takes a write by
// hand, but one such object is enough to send a listing that resumes by the
// name alone behind it or ahead of it.
var _ = Describe("a metadata listing beside objects stored under a locator", cephtest.CheckCluster, func() {
	var (
		c *site
		s *driver.Store
	)
	BeforeEach(func(ctx SpecContext) {
		c = newIndexSite(ctx)
		var err error
		s, err = openOn(ctx, c, nil, driver.Options{})
		Expect(err).NotTo(HaveOccurred())
	})
	// write sends w to the object oid under locator, "" for none.
	write := func(ctx context.Context, ns, oid, locator string, w *radosclient.WriteOp) {
		GinkgoHelper()
		at := c.Place(rookMetaPool, ns)
		p, err := c.Direct.Pool(ctx, at.Name, at.NS)
		Expect(err).NotTo(HaveOccurred())
		defer func() { Expect(p.Close()).To(Succeed()) }()
		_, err = p.WithLocator(locator).Write(ctx, oid, w, radosclient.OpFlagNone)
		Expect(err).NotTo(HaveOccurred())
	}
	store := func(ctx context.Context, ns, oid, locator string) {
		GinkgoHelper()
		w := radosclient.NewWriteOp()
		w.Create(false)
		write(ctx, ns, oid, locator, w)
	}
	// list is the section listed by pages of n, by no more of them than its
	// want keys fill.
	list := func(ctx context.Context, section string, n, want int) []string {
		GinkgoHelper()
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		var all []string
		marker, more := "", true
		for page := 0; more; page++ {
			Expect(page).To(BeNumerically("<=", want/n), "the listing by %d ends", n)
			keys, next, follows, err := s.List(ctx, section, marker, n)
			Expect(err).NotTo(HaveOccurred())
			all = append(all, keys...)
			marker, more = next, follows
		}
		return all
	}

	for _, sec := range []struct {
		name, ns string
		oid      func(key string) string
		other    string // names no object of the section
	}{
		{"user", locatedUsers, func(k string) string { return k }, "o%02d.buckets"},
		{"bucket", rookRoot, func(k string) string { return k }, ".o%02d"},
		{"bucket.instance", rookRoot, func(k string) string { return ".bucket.meta." + k }, "o%02d"},
	} {
		DescribeTable("gives each key of the section "+sec.name+" once, by pages of any size",
			func(ctx SpecContext, keys int, locatorOf func(i int) string, others int) {
				var want []string
				for i := range keys {
					k := fmt.Sprintf("k%02d", i)
					store(ctx, sec.ns, sec.oid(k), locatorOf(i))
					want = append(want, k)
				}
				for i := range others {
					store(ctx, sec.ns, fmt.Sprintf(sec.other, i), fmt.Sprintf("loc%02d", i))
				}
				whole := list(ctx, sec.name, 1000, keys)
				Expect(whole).To(ConsistOf(want))
				for _, n := range []int{1, 3, 7} {
					Expect(list(ctx, sec.name, n, keys)).To(Equal(whole), "by %d", n)
				}
			},
			Entry("each under a locator of its own", 30, func(i int) string { return fmt.Sprintf("loc%02d", i) }, 0),
			Entry("one of them under a locator", 31, func(i int) string {
				if i == 15 {
					return "loc"
				}
				return ""
			}, 0),
			Entry("beside objects under locators that are no key", 8, func(int) string { return "" }, 60),
			Entry("all of one hash, under one locator", 12, func(int) string { return "loc" }, 0),
			Entry("placed by each other's names", 20, func(i int) string { return sec.oid(fmt.Sprintf("k%02d", (i+7)%20)) }, 0),
		)
	}

	It("lists a name stored with a locator and without one twice", func(ctx SpecContext) {
		store(ctx, locatedUsers, "twice", "")
		store(ctx, locatedUsers, "twice", "loc")
		store(ctx, locatedUsers, "once", "")
		for _, n := range []int{1, 2, 1000} {
			Expect(list(ctx, "user", n, 3)).To(ConsistOf("once", "twice", "twice"), "by %d", n)
		}
	})

	It("goes from one locator to another of the same hash, whose objects' names sort before the first's", func(ctx SpecContext) {
		ns := c.Place(rookMetaPool, locatedUsers).NS
		var pair []string
		for seen, i := map[uint32]string{}, 0; pair == nil; i++ {
			locator := fmt.Sprintf("loc%d", i)
			h := radosclient.PlacementHash(ns, locator)
			if other, ok := seen[h]; ok {
				pair = []string{other, locator}
			}
			seen[h] = locator
		}
		slices.Sort(pair)
		store(ctx, locatedUsers, "y", pair[0])
		store(ctx, locatedUsers, "z", pair[0])
		store(ctx, locatedUsers, "a", pair[1])
		store(ctx, locatedUsers, "b", pair[1])
		for _, n := range []int{1, 2, 3, 1000} {
			Expect(list(ctx, "user", n, 4)).To(Equal([]string{"y", "z", "a", "b"}), "by %d", n)
		}
	})

	It("goes on after the last object of a page once that is removed", func(ctx SpecContext) {
		for i := range 12 {
			store(ctx, locatedUsers, fmt.Sprintf("k%02d", i), fmt.Sprintf("loc%02d", i))
		}
		whole := list(ctx, "user", 1000, 12)
		page, marker, more, err := s.List(ctx, "user", "", 5)
		Expect(err).NotTo(HaveOccurred())
		Expect(more).To(BeTrue())
		Expect(page).To(Equal(whole[:5]))
		w := radosclient.NewWriteOp()
		w.Remove()
		write(ctx, locatedUsers, page[4], "loc"+strings.TrimPrefix(page[4], "k"), w)
		rest, _, more, err := s.List(ctx, "user", marker, 1000)
		Expect(err).NotTo(HaveOccurred())
		Expect(more).To(BeFalse())
		Expect(rest).To(Equal(whole[5:]))
	})

	It("sends one listing a page where no object has a locator", func(ctx SpecContext) {
		for i := range 8 {
			store(ctx, locatedUsers, fmt.Sprintf("k%02d", i), "")
		}
		sent := c.Record(cephtap.In(c.Place(rookMetaPool, locatedUsers)))
		Expect(list(ctx, "user", 3, 8)).To(HaveLen(8))
		Expect(sent.Ops()).To(And(HaveLen(3), HaveEach(HaveField("Kind", cephtap.KindList))))
	})

	It("finds the user who holds an access key wherever the walk for one meets a located object", func(ctx SpecContext) {
		DeferCleanup(driver.SetHolderWalkPageForTest(1))
		user := func(id, key string) meta.UserInfo {
			info := meta.NewUserInfo()
			info.UserID = meta.UserID{ID: id}
			if key != "" {
				info.AccessKeys = map[string]meta.AccessKey{key: {ID: key, Secret: "s"}}
			}
			return info
		}
		// Each user holds an inactive key that no index records, so whichever
		// comes after a located object, a key of one that does is asked for.
		var ids []string
		for i := range 8 {
			ids = append(ids, fmt.Sprintf("u%d", i))
			seedUser(c, user(ids[i], "AK"+ids[i]), nil, meta.ObjVersion{Ver: 1, Tag: "_" + ids[i]})
		}
		for i := range 4 {
			store(ctx, locatedUsers, fmt.Sprintf("stray%d", i), fmt.Sprintf("loc%d", i))
		}
		for _, id := range slices.Backward(ids) {
			walk, cancel := context.WithTimeout(ctx, 30*time.Second)
			taker := &op.UserRecord{Info: user("taker", "AK"+id)}
			Expect(s.PutUser(walk, taker, op.PutUserOptions{})).To(MatchError(op.ErrKeyExists), id)
			cancel()
		}
	})
})
