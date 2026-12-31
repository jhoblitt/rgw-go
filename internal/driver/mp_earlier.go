package driver

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"slices"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// maxEarlierSearch caps earlierBudget.
const maxEarlierSearch = time.Minute

// errSearchTime ends an earlierSearch whose time is up.
var errSearchTime = errors.New("no time left to look for its stripes")

// resentPart is a part sent more than once, as its record describes it.
type resentPart struct {
	num uint32
	// last is the manifest of its last upload, the only one the record keeps,
	// and stripes how many that has.
	last    meta.Manifest
	stripes uint64
}

// earlierSearch is what a request knows of the earlier uploads of an upload's
// parts. The rounds of an abort share it: a part sent meanwhile cancels a round,
// and what the next one looks for is then that part's upload alone, since the
// number of stripes an upload was sent in does not change.
type earlierSearch struct {
	// until is when to stop looking.
	until time.Time
	// ends are the stripe counts known of each part's uploads, without
	// repeats, by the part's number.
	ends map[uint32][]uint64
	// uploads are the uploads met, by their heads' names (meta.MultipartPartName).
	uploads map[string]*earlierUpload
}

// knows adds n to the stripe counts of part num's uploads.
func (q *earlierSearch) knows(num uint32, n uint64) {
	if q.ends == nil {
		q.ends = map[uint32][]uint64{}
	}
	if !slices.Contains(q.ends[num], n) {
		q.ends[num] = append(q.ends[num], n)
	}
}

// upload is the earlier upload of part under prefix, with what q knows of it.
func (q *earlierSearch) upload(part *resentPart, prefix string) *earlierUpload {
	name := meta.MultipartPartName(prefix, part.num)
	e := q.uploads[name]
	if e == nil {
		if q.uploads == nil {
			q.uploads = map[string]*earlierUpload{}
		}
		e = &earlierUpload{prefix: prefix}
		q.uploads[name] = e
	}
	e.part = part
	return e
}

// earlierUpload is an upload of a part that a later one replaced, of which the
// part's record keeps the prefix alone (past_prefixes).
//
// Its objects are its own. The class refuses to register a part under a prefix
// the part had before
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L4375-L4391 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L4777-L4793 at v20.2.4),
// so an UploadPart that writes under it again, the GC having removed its head,
// never becomes the part; one under way anywhere else writes under a prefix
// the record does not name yet; and another part's number is in the names of
// its objects. That leaves a completed object that took the part before it was
// sent again, whose uploads the caller leaves out (partCleanup.seen,
// namedParts), and a copy of one, whose reference outlives the GC's.
type earlierUpload struct {
	part   *resentPart
	prefix string
	// stripes is how many stripes it was sent in, 0 until findEnd finds that.
	stripes uint64
	// tried is how many of its part's known ends findEnd has looked for it from.
	tried int
	// err is what ended the search for it.
	err error
}

// count is how many stripes e is retired by.
func (e *earlierUpload) count() uint64 { return cmp.Or(e.stripes, e.part.stripes) }

// manifest is the manifest of e's part with n stripes.
func (e *earlierUpload) manifest(n uint64) meta.Manifest {
	m := e.part.last
	if n != e.part.stripes {
		m.ObjSize = (n-1)*m.Rules[0].StripeMaxSize + 1
	}
	return m
}

// onePart reports that every stripe m can lay out is of one part, as in the
// manifest every gateway writes for a part (meta.NewPartManifest). Past a
// rule's part size, or at another rule, come the stripes of another.
func onePart(m *meta.Manifest) bool {
	r, ok := m.Rules[0]
	return ok && len(m.Rules) == 1 && r.PartSize == 0
}

// earlierBudget is how long a request may look for the ends of earlier
// uploads. A client may send a part any number of times, so the search is held
// well inside the term of the lock its request holds, whose lapse would undo an
// abort at every try.
func (s *Store) earlierBudget() time.Duration {
	if s.mp.lockMaxTime <= 0 {
		return maxEarlierSearch
	}
	return min(maxEarlierSearch, s.mp.lockMaxTime/4)
}

// lookEarlier looks for how many stripes each of the earlier uploads retired
// into c has (findEnd): the record of a part says only how many its last upload
// has, by which radosgw retires them all and leaves the rest
// (docs/ceph-upstream-bugs.md, "radosgw retires a part's earlier uploads by the
// stripes of its last one").
//
// It costs nothing when no part was sent again, and otherwise two stats for an
// upload of as many stripes as the last, partHeadStats at a time.
//
// An upload whose end it does not find is retired as radosgw retires it. So is
// one whose search failed or had no time left, which is logged: to fail the
// request instead would keep an upload that no later one could end either, and,
// once a completion wrote its head, let a radosgw's abort of it, which knows no
// completion record, free the object's own parts.
func (s *Store) lookEarlier(ctx context.Context, uploadID string, c *partCleanup) {
	if len(c.earlier) == 0 {
		return
	}
	if missed := s.findEarlier(ctx, c.search, c.earlier); len(missed) > 0 {
		slog.ErrorContext(ctx, "gave up looking for the stripes of parts sent again; those past the part's last upload are leaked",
			slog.String("upload", uploadID), slog.Int("uploads", len(missed)), slog.Any("error", missed[0].err))
	}
}

// retired is every stripe of the uploads retired into c, one upload's at a time.
// A client may send a part in one byte any number of times and then in as many
// stripes as a part has, so that all of them at once, where the ends were not
// found, are more than a gateway can hold (docs/ceph-upstream-bugs.md,
// "radosgw's completion queues a part's earlier uploads by the size of its last,
// however many there are").
func (s *Store) retired(ctx context.Context, c *partCleanup) iter.Seq[rgw.GCObj] {
	return func(yield func(rgw.GCObj) bool) {
		each := func(m meta.Manifest, prefix string) bool {
			chain, _, err := s.stripesOf(m, prefix)
			if err != nil { // the part's own manifest was walked when it was retired
				slog.ErrorContext(ctx, "failed to retire an upload of a part; its stripes are leaked", slog.String("prefix", prefix), slog.Any("error", err))
			}
			for _, o := range chain {
				if !yield(o) {
					return false
				}
			}
			return true
		}
		for i := range c.uploads {
			if m := c.uploads[i].manifest; !each(m, m.Prefix) {
				return
			}
		}
		for _, e := range c.earlier {
			if !each(e.manifest(e.count()), e.prefix) {
				return
			}
		}
		for _, o := range c.strays {
			if !yield(o) {
				return
			}
		}
	}
}

// findEarlier looks for the end of each of uploads that q has not looked for
// yet, and returns those whose search failed. An upload not found from the ends
// known of its part is looked for again from those found since.
func (s *Store) findEarlier(ctx context.Context, q *earlierSearch, uploads []*earlierUpload) (missed []*earlierUpload) {
	ctx, cancel := context.WithTimeout(ctx, q.until.Sub(s.now()))
	defer cancel()
	left := slices.Clone(uploads)
	for {
		left = slices.DeleteFunc(left, func(e *earlierUpload) bool {
			return e.stripes > 0 || e.err != nil || e.tried == len(q.ends[e.part.num])
		})
		if len(left) == 0 {
			return missed
		}
		var g errgroup.Group
		g.SetLimit(partHeadStats)
		for _, e := range left {
			g.Go(func() error {
				e.err = s.findEnd(ctx, q, e)
				return nil
			})
		}
		_ = g.Wait() //nolint:errcheck // each upload keeps its own error
		for _, e := range left {
			if e.stripes > 0 {
				q.knows(e.part.num, e.stripes)
			}
			if e.err != nil {
				missed = append(missed, e)
			}
		}
	}
}

// findEnd sets e.stripes to how many stripes e was sent in, or leaves it 0 when
// it finds none stored.
//
// A part registers once every stripe of it is stored, so e had them all. Those
// gone since are its first: a radosgw's completion queues the earlier uploads
// of each part it assembles, by the stripes of the part's upload then, before
// it can refuse a later part or lose the head write
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L3483-L3577 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L4327-L4421 at v20.2.4),
// and the part may be sent again, in fewer stripes, before the GC runs. What
// stands is then one run of stripes that starts at 0 or at the end of a later
// upload, and ends where e did. A stripe of it is looked for at the last
// upload's end first, which settles an upload of as many stripes in two stats.
func (s *Store) findEnd(ctx context.Context, q *earlierSearch, e *earlierUpload) error {
	ends := q.ends[e.part.num]
	var from []uint64
	if e.tried == 0 {
		from = []uint64{e.part.stripes - 1, 0}
	}
	from = append(from, ends[e.tried:]...)
	e.tried = len(ends)
	if !onePart(&e.part.last) {
		return nil
	}
	for _, n := range from {
		stands, err := s.stripeStands(ctx, q, e, n)
		if err != nil {
			return err
		}
		if stands {
			e.stripes, err = s.endPast(ctx, q, e, n)
			return err
		}
	}
	return nil
}

// endPast is the number of the first stripe of e past low, which stands, that
// does not. It doubles its step until it is past the run and then halves it, so
// that it takes the logarithm of the run's length in stats.
func (s *Store) endPast(ctx context.Context, q *earlierSearch, e *earlierUpload, low uint64) (uint64, error) {
	step, growing := uint64(1), true
	for step > 0 {
		stands, err := s.stripeStands(ctx, q, e, low+step)
		if err != nil {
			return 0, err
		}
		if stands {
			low += step
		}
		growing = growing && stands
		if growing {
			step *= 2
		} else {
			step /= 2
		}
	}
	return low + 1, nil
}

// stripeStands reports whether stripe n of e is stored, while q has time to ask.
func (s *Store) stripeStands(ctx context.Context, q *earlierSearch, e *earlierUpload, n uint64) (bool, error) {
	if !s.now().Before(q.until) {
		return false, errSearchTime
	}
	m := underPrefix(e.manifest(n+1), e.prefix)
	it, err := m.Seek(n * m.Rules[0].StripeMaxSize)
	if err != nil {
		return false, fmt.Errorf("%w: finding stripe %d under %s: %w", op.ErrUnknown, n, e.prefix, err)
	}
	obj, placement, _ := it.Location()
	ref, err := s.rawRef(ctx, placement, obj)
	if err == nil {
		rop := radosclient.NewReadOp()
		rop.Stat()
		_, err = ref.pool.Read(ctx, ref.oid, rop, radosclient.OpFlagNone)
	}
	if errors.Is(err, radosclient.ErrNotFound) {
		return false, nil
	}
	return err == nil, op.FromRADOS(err, op.ScopeObject)
}

// queueRetired sends the stripes of the uploads retired into c to the GC under
// the upload id, while may allows it, and drops them from c. What may refuses is
// left, and logged.
func (s *Store) queueRetired(ctx context.Context, up *op.Upload, c *partCleanup, may func() bool) {
	if sent, all := s.enqueueGCWhile(ctx, s.retired(ctx, c), up.ID, may); !all {
		logLeft(ctx, up, c, sent, "the lock on a completed upload may have lapsed; what it had yet to free is leaked")
	}
	c.uploads, c.earlier, c.strays = nil, nil, nil
}

// logUnanswered is logLeft for a request whose removal of the upload failed with
// err, if that says that no answer came: nothing of c is queued, and the upload
// may be gone.
func logUnanswered(ctx context.Context, up *op.Upload, c *partCleanup, err error) {
	if errors.Is(err, op.ErrRequestTimedOut) {
		logLeft(ctx, up, c, 0, "the removal of the upload was not answered; if it took effect, they are leaked")
	}
}

// partsLogged is how many uploads of parts a line of logLeft names. A name has
// up to a key's 1024 bytes.
const partsLogged = 10

// leftPart is an upload of a part as logLeft names it: its objects are the
// bucket marker's __multipart_<Prefix>.<Part> and __shadow_<Prefix>.<Part>_<n>.
type leftPart struct {
	Part   uint32
	Prefix string
}

// logLeft logs why the uploads retired into c stay stored, and names them, all
// but those the first sent of its stripes are. Once the upload and their index
// entries are gone only a search for orphans finds them otherwise, as a part sent
// again has a random prefix.
func logLeft(ctx context.Context, up *op.Upload, c *partCleanup, sent int, why string) {
	count, parts := 0, make([]leftPart, 0, partsLogged)
	add := func(num uint32, prefix string, stripes int) {
		if sent -= stripes; sent >= 0 {
			return
		}
		count++
		if count <= partsLogged {
			parts = append(parts, leftPart{Part: num, Prefix: prefix})
		}
	}
	for i := range c.uploads {
		add(c.uploads[i].num, c.uploads[i].manifest.Prefix, c.uploads[i].stripes)
	}
	for _, e := range c.earlier {
		add(e.part.num, e.prefix, int(e.count())) //nolint:gosec // a part's stripes
	}
	if count == 0 {
		return
	}
	slog.ErrorContext(ctx, "uploads of parts are left stored", slog.String("why", why),
		slog.String("bucket", up.Bucket.Info.Bucket.Name), slog.String("key", up.Key.Name), slog.String("upload", up.ID),
		slog.Int("count", count), slog.Any("parts", parts))
}

// uploadGone is queueRetired's may for a request that has removed the upload by
// an op that asserts its lock: no completion can come to name what is left of it.
func uploadGone() bool { return true }
