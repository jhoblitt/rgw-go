package driver

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
)

var _ = Describe("a removal's index completion on the entry as read", func() {
	at := func(pool int64, epoch uint64) rgw.EntryVer { return rgw.EntryVer{Pool: pool, Epoch: epoch} }
	DescribeTable("one that the class would skip goes as a cancel at the entry's version",
		func(ver, has rgw.EntryVer, mod rgw.ModifyOp, sent rgw.EntryVer) {
			names := []rgw.ObjKey{{Name: "besides"}}
			c := unlowered(rgw.CompleteOp{Op: rgw.OpDel, Tag: "t", Ver: ver, RemoveObjs: names}, rgw.DirEntry{Exists: true, Ver: has})
			Expect([]any{c.Op, c.Ver, c.Tag, c.RemoveObjs}).To(Equal([]any{mod, sent, "t", names}))
		},
		Entry("older", at(7, 4), at(7, 5), rgw.OpCancel, at(7, 5)),
		Entry("of the entry's version", at(7, 5), at(7, 5), rgw.OpCancel, at(7, 5)),
		Entry("newer", at(7, 6), at(7, 5), rgw.OpDel, at(7, 6)),
		Entry("of another pool", at(8, 4), at(7, 5), rgw.OpDel, at(8, 4)),
		Entry("at epoch 0", at(7, 0), at(7, 5), rgw.OpDel, at(7, 0)),
	)
	DescribeTable("one without a version of its own goes above the entry's",
		func(en rgw.DirEntry, mod rgw.ModifyOp, sent rgw.EntryVer) {
			c := removing(rgw.CompleteOp{Op: rgw.OpDel, Tag: "t", Ver: at(-1, 0)}, en)
			Expect([]any{c.Op, c.Ver, c.Tag}).To(Equal([]any{mod, sent, "t"}))
		},
		Entry("that exists", rgw.DirEntry{Exists: true, Ver: at(7, 5)}, rgw.OpDel, at(7, 6)),
		Entry("that a radosgw's cancel has put back", rgw.DirEntry{Exists: true, Ver: at(-1, 0)}, rgw.OpDel, at(-1, 0)),
		Entry("that does not exist", rgw.DirEntry{Ver: at(7, 5)}, rgw.OpCancel, at(7, 5)),
	)
	DescribeTable("the last op on an entry that a link has listed goes as an ADD that is applied",
		func(c rgw.CompleteOp, has rgw.EntryVer, want rgw.CompleteOp) {
			Expect(listing(c, rgw.DirEntry{Ver: has, Meta: rgw.DirEntryMeta{ETag: "listed"}})).To(Equal(want))
		},
		Entry("a write in place", rgw.CompleteOp{Op: rgw.OpAdd, Tag: "t", Ver: at(7, 6), Meta: rgw.DirEntryMeta{ETag: "its"}}, at(7, 5),
			rgw.CompleteOp{Op: rgw.OpAdd, Tag: "t", Ver: at(7, 6), Meta: rgw.DirEntryMeta{ETag: "its"}}),
		Entry("one that the class would skip", rgw.CompleteOp{Op: rgw.OpAdd, Tag: "t", Ver: at(7, 5), Meta: rgw.DirEntryMeta{ETag: "its"}}, at(7, 5),
			rgw.CompleteOp{Op: rgw.OpAdd, Tag: "t", Ver: at(7, 0), Meta: rgw.DirEntryMeta{Category: rgw.CategoryMain, ETag: "listed"}}),
		Entry("a cancel", rgw.CompleteOp{Op: rgw.OpCancel, Tag: "t", Ver: at(-1, 0)}, at(7, 5),
			rgw.CompleteOp{Op: rgw.OpAdd, Tag: "t", Ver: at(7, 0), Meta: rgw.DirEntryMeta{Category: rgw.CategoryMain, ETag: "listed"}}),
	)
})
