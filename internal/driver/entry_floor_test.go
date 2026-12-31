package driver

import (
	"context"
	"errors"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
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
	DescribeTable("one of a delete that found nothing is decided on the head, unless the entry's version is a later one",
		func(ver rgw.EntryVer, stored bool, mod rgw.ModifyOp, heads int) {
			x := &indexOp{obj: meta.Obj{Key: meta.ObjKey{Name: "k", Instance: "v1"}}, headSent: time.Now(), foundNothing: true}
			read := 0
			c, taken, err := x.settled(rgw.CompleteOp{Op: rgw.OpDel, Ver: ver}, rgw.DirEntry{Ver: at(7, 5)}, func() (*op.ObjectState, error) {
				read++
				return &op.ObjectState{Exists: stored}, nil
			})
			Expect(errors.Join(taken, err)).NotTo(HaveOccurred())
			Expect([]any{c.Op, read}).To(Equal([]any{mod, heads}))
		},
		Entry("that of the removal before it", at(7, 5), false, rgw.OpDel, 1),
		Entry("above the removal's", at(7, 6), false, rgw.OpDel, 1),
		Entry("above it, with data stored since", at(7, 6), true, rgw.OpCancel, 1),
		Entry("below it", at(7, 4), false, rgw.OpCancel, 0),
	)
	DescribeTable("one is decided on what is stored",
		func(ns string, sent time.Duration, foundNothing, want bool) {
			x := &indexOp{s: &Store{w: &writer{}}, obj: meta.Obj{Key: meta.ObjKey{Name: "k", NS: ns}}, foundNothing: foundNothing}
			x.s.w.completions = newCompletionManager(context.Background(), x.s)
			DeferCleanup(x.s.w.completions.cancel)
			if sent > 0 {
				x.headSent = time.Now().Add(-sent)
			}
			Expect(x.onStored()).To(Equal(want))
		},
		Entry("over a second after its head write was sent", "", 1100*time.Millisecond, false, true),
		Entry("but not before", "", 100*time.Millisecond, false, false),
		Entry("where it found nothing", "", 100*time.Millisecond, true, true),
		Entry("but not a part's", "multipart", time.Minute, true, false),
		Entry("but not one without a head write", "", time.Duration(0), false, false),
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
