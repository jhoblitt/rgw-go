package driver

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jhoblitt/rgw-go/internal/cls/version"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// versionLineEvery is the least time between two of versionReplies' lines.
const versionLineEvery = time.Second

// versionReplies decodes the replies of the version class's read and logs
// those that do not decode. A fault of the decoder meets every read, and one
// DeleteObjects reads a thousand heads, so a reply gets a line at most once
// every versionLineEvery, and at the end of that time one more line counts
// those that got none. A gc shard's always gets its line: a pass reads each
// shard's version until one fails, and no client makes a pass. The zero value
// is ready for use, by any number of goroutines.
type versionReplies struct {
	mu       sync.Mutex
	next     time.Time   // when the next line may go out
	unlogged int         // the replies without a line that no count has yet
	counting *time.Timer // runs count at next, once unlogged is not 0
}

// decode is the version that res, a read of what of names, holds. A reply that
// does not decode is InternalError, where radosgw goes on with version 0
// (docs/differences.md, "A version reply that does not decode fails the read").
// The decoder's error is logged here alone, since not every caller's answer is
// logged: a write's inDoubt is not. The error is no undecodableHead: the fault
// is not the head's, and a purge leaves one of those behind (beyondRemoval).
func (f *versionReplies) decode(ctx context.Context, res *version.ReadResult, of versionHolder) (version.ObjVersion, error) {
	v, err := res.Version()
	if err == nil {
		return v, nil
	}
	if of.shard != "" || f.line(time.Now()) {
		slog.LogAttrs(ctx, slog.LevelError, "a version reply does not decode", append(of.attrs(), slog.Any("error", err))...)
	}
	return version.ObjVersion{}, fmt.Errorf("%w: the version reply of %s does not decode", op.ErrInternalError, of)
}

// line reports whether a reply that did not decode at now gets a line. One
// that gets none is left to count.
func (f *versionReplies) line(now time.Time) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !now.Before(f.next) {
		f.next = now.Add(versionLineEvery)
		return true
	}
	if f.unlogged == 0 {
		f.counting = time.AfterFunc(f.next.Sub(now), f.count)
	}
	f.unlogged++
	return false
}

// count logs how many replies got no line since the last count. They are of
// many requests, so the line is of none.
func (f *versionReplies) count() {
	f.mu.Lock()
	n := f.unlogged
	f.unlogged = 0
	f.mu.Unlock()
	if n > 0 {
		slog.LogAttrs(context.Background(), slog.LevelError, "more version replies do not decode", slog.Int("replies", n))
	}
}

// close counts at once the replies whose count is still to come.
func (f *versionReplies) close() {
	f.mu.Lock()
	if f.counting != nil {
		f.counting.Stop()
	}
	f.mu.Unlock()
	f.count()
}

// versionHolder names what a version was read of: a gc shard, or else the
// meta object of upload upload of key in rec's bucket, or with no upload that
// key's own head.
type versionHolder struct {
	shard  string
	rec    *op.BucketRecord
	key    meta.ObjKey
	upload string
}

func (h versionHolder) String() string {
	switch {
	case h.shard != "":
		return "the gc shard " + h.shard
	case h.upload != "":
		return fmt.Sprintf("the meta object of upload %s of %s/%s", h.upload, h.rec.Info.Bucket.Name, h.key.Name)
	}
	return versionName(h.rec, h.key)
}

func (h versionHolder) attrs() []slog.Attr {
	if h.shard != "" {
		return []slog.Attr{slog.String("shard", h.shard)}
	}
	attrs := []slog.Attr{slog.String("bucket", h.rec.Info.Bucket.Name), slog.String("key", h.key.Name)}
	if h.upload != "" {
		return append(attrs, slog.String("upload", h.upload))
	}
	return append(attrs, slog.String("instance", h.key.Instance))
}
