package rgwpause

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jhoblitt/rgw-go/internal/meta"
)

// A Hold whose request did not wait for its Release ended with one of these.
var (
	// ErrLimit says that the request went on by itself.
	ErrLimit = errors.New("the request went on by itself, as the limit of a hold passed")
	// ErrGone says that radosgw ended, by Kill or by itself. A request held
	// then was never sent.
	ErrGone = errors.New("radosgw is gone")
	// ErrLocked says that the request was not held at all.
	ErrLocked = errors.New("radosgw sends this request under a lock that its other requests need, so it cannot be held")
)

// ErrUnmatched is the error for a Hold no request matched.
var ErrUnmatched = errors.New("no request matched")

// ErrNamesNothing is the error for an At without a pool and without an object.
var ErrNamesNothing = errors.New("a hold names the pool or the object of its request")

// maxField bounds a field of a request, so that a broken frame cannot make the
// Listener allocate without end.
const maxField = 16 << 20

// Call is a request radosgw is about to send to RADOS.
type Call struct {
	// Form is the librados call: "operate write", "aio_operate read",
	// "remove". It is "objecter" for a request that goes past librados, of
	// which nothing else is known.
	Form string
	// Pool is the pool and the namespace.
	Pool   meta.Pool
	Object string
	// Steps are the operation's steps in order: "create", "setxattr" and the
	// attribute's name, "exec" and the class and method, "exec rgw.bucket_prepare_op".
	Steps []string
}

// String is the call on one line.
func (c Call) String() string {
	return fmt.Sprintf("%s %s/%q [%s]", c.Form, c.Pool, c.Object, strings.Join(c.Steps, "; "))
}

// Has reports whether step is one of the call's steps.
func (c Call) Has(step string) bool { return slices.Contains(c.Steps, step) }

// At names the request a Hold waits for: the Nth, or the first when Nth is
// zero, of those that go to Pool and to Object and have Step. A part left
// empty matches every request, but Pool or Object is always there: a radosgw
// also sends requests by itself, every few seconds and with its threads off
// too, and only what they go to tells them from those of a spec's request.
type At struct {
	Pool   meta.Pool
	Object string
	Step   string
	Nth    int
	// MayTakeNone has a spec whose radosgw sends no such request pass.
	MayTakeNone bool
}

func (at At) matches(c Call) bool {
	return (at.Pool == meta.Pool{} || at.Pool == c.Pool) && (at.Object == "" || at.Object == c.Object) &&
		(at.Step == "" || c.Has(at.Step))
}

// Listener hears the requests of the radosgws started with its Env and holds
// those its Holds name.
type Listener struct {
	socket net.Listener
	path   string
	limit  time.Duration
	locked func(Call) bool // whether radosgw sends the request under a lock its others need
	served sync.WaitGroup

	mu     sync.Mutex
	conns  map[net.Conn]bool
	closed bool
	calls  []Call
	holds  []*Hold
	broken []error
}

// Hold is one request held before it is sent, or waited for.
type Hold struct {
	listener *Listener
	at       At
	matched  int           // requests seen so far that at matches
	taken    chan struct{} // closed once a request matched, call
	call     Call
	let      chan struct{} // closed by Release
	once     sync.Once
	ended    chan struct{} // closed once no request is held or waited for; err is how it ended
	err      error
}

// Listen listens on a socket in dir, which only the radosgw's user and the
// spec's should be able to enter. A request held for longer than limit, whole
// seconds, goes on by itself.
func Listen(ctx context.Context, dir string, limit time.Duration) (*Listener, error) {
	return listen(ctx, dir, limit, func(Call) bool { return false })
}

func listen(ctx context.Context, dir string, limit time.Duration, locked func(Call) bool) (*Listener, error) {
	if limit < time.Second || limit%time.Second != 0 {
		return nil, fmt.Errorf("the limit is not whole seconds: %s", limit)
	}
	path := filepath.Join(dir, "pause.sock")
	socket, err := new(net.ListenConfig).Listen(ctx, "unix", path)
	if err != nil {
		return nil, fmt.Errorf("listening for a radosgw's requests: %w", err)
	}
	l := &Listener{socket: socket, path: path, limit: limit, locked: locked, conns: map[net.Conn]bool{}}
	l.served.Go(l.accept)
	return l, nil
}

// Env is what the environment of a radosgw needs, and of no other process, for
// its requests to be heard: lib is Build's library.
func (l *Listener) Env(lib string) []string {
	return []string{
		"LD_PRELOAD=" + lib,
		"RGW_PAUSE_SOCKET=" + l.path,
		"RGW_PAUSE_LIMIT=" + strconv.Itoa(int(l.limit/time.Second)),
	}
}

// Hold holds one request, the one at names among those that come from now on.
// Of two Holds due at the same request the older takes it, and the other the
// next that matches. The caller releases it.
func (l *Listener) Hold(at At) (*Hold, error) {
	if (at.Pool == meta.Pool{}) && at.Object == "" {
		return nil, fmt.Errorf("%w: %+v", ErrNamesNothing, at)
	}
	h := &Hold{listener: l, at: at, taken: make(chan struct{}), let: make(chan struct{}), ended: make(chan struct{})}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.holds = append(l.holds, h)
	return h, nil
}

// Calls are the requests heard so far, in the order they came.
func (l *Listener) Calls() []Call {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.calls)
}

// Close hangs up, after which every request goes on unasked, the held ones
// too. Its error is that of a connection that did not carry requests.
func (l *Listener) Close() error {
	l.mu.Lock()
	l.closed = true
	for conn := range l.conns {
		_ = conn.Close() //nolint:errcheck // a connection radosgw closed first is as good
	}
	l.mu.Unlock()
	err := l.socket.Close()
	l.served.Wait()
	return errors.Join(append(l.broken, err)...)
}

// Reached waits until radosgw is about to send the request, which stays
// unsent until Release. It waits no longer than the Listener's limit. Its error
// is ErrUnmatched when no request came, and Release's when one came and is held
// no more.
func (h *Hold) Reached(ctx context.Context) (Call, error) {
	ctx, cancel := context.WithTimeout(ctx, h.listener.limit)
	defer cancel()
	select {
	case <-h.taken:
		return h.call, h.lost()
	case <-h.ended:
		return h.call, h.err
	case <-ctx.Done():
		return Call{}, fmt.Errorf("%w: %w", h.unmatched(), context.Cause(ctx))
	}
}

// Release lets the request go. It returns nil when radosgw was still held and
// has gone on, and otherwise how the hold ended before: ErrLimit, ErrGone,
// ErrLocked, net.ErrClosed after the Listener's Close, or ErrUnmatched when no
// request came, after which none is held. A second Release returns the same.
func (h *Hold) Release() error {
	h.once.Do(func() {
		if h.withdrawn() {
			h.end(h.unmatched())
		}
		close(h.let)
	})
	<-h.ended
	return h.err
}

// end notes how the hold ended, once.
func (h *Hold) end(err error) {
	h.err = err
	close(h.ended)
}

// lost is how the hold ended if that was not by its Release, and nil while the
// request is held or waited for.
func (h *Hold) lost() error {
	select {
	case <-h.ended:
		return h.err
	default:
		return nil
	}
}

// withdrawn takes h off the Listener's list, and reports false when a request
// matched it already.
func (h *Hold) withdrawn() bool {
	l := h.listener
	l.mu.Lock()
	defer l.mu.Unlock()
	i := slices.Index(l.holds, h)
	if i < 0 {
		return false
	}
	l.holds = slices.Delete(l.holds, i, i+1)
	return true
}

func (h *Hold) unmatched() error {
	calls := h.listener.Calls()
	lines := make([]string, len(calls))
	for i, c := range calls {
		lines[i] = "\n\t" + c.String()
	}
	return fmt.Errorf("%w: %+v; heard %d:%s", ErrUnmatched, h.at, len(calls), strings.Join(lines, ""))
}

// accept serves each connection until Close.
func (l *Listener) accept() {
	for {
		conn, err := l.socket.Accept()
		if err != nil {
			return
		}
		l.mu.Lock()
		if l.closed {
			l.mu.Unlock()
			_ = conn.Close() //nolint:errcheck // radosgw goes on either way
			return
		}
		l.conns[conn] = true
		l.mu.Unlock()
		l.served.Go(func() { l.serve(conn) })
	}
}

// serve answers the requests of one of radosgw's threads until either side
// hangs up.
func (l *Listener) serve(conn net.Conn) {
	r := bufio.NewReader(conn)
	for {
		call, err := readCall(r)
		if err == nil {
			if h := l.heard(call); h != nil {
				err = h.wait(conn, r)
				h.end(err)
			} else {
				_, err = conn.Write([]byte{'g'})
			}
		}
		if err != nil {
			l.hangUp(conn, err)
			return
		}
	}
}

// wait keeps the request held until Release, and is nil when the request
// waited for it: the library has the last word, as its limit can pass while
// the answer is on its way.
func (h *Hold) wait(conn net.Conn, r *bufio.Reader) error {
	type word struct {
		how byte
		err error
	}
	last := make(chan word, 1)
	go func() {
		how, err := r.ReadByte()
		last <- word{how, err}
	}()
	var w word
	select {
	case <-h.let:
		_, _ = conn.Write([]byte{'r'}) //nolint:errcheck // the library's word says whether it came
		w = <-last
	case w = <-last:
	}
	switch {
	case errors.Is(w.err, net.ErrClosed):
		return fmt.Errorf("the listener closed: %w", w.err)
	case w.err != nil:
		return ErrGone
	case w.how == 'k':
		return nil
	case w.how == 'l':
		return ErrLimit
	}
	return fmt.Errorf("%q from a held request", w.how)
}

// heard notes call and returns the Hold that keeps it, or nil.
func (l *Listener) heard(call Call) *Hold {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, call)
	taker := -1
	for i, h := range l.holds {
		if !h.at.matches(call) {
			continue
		}
		h.matched++
		if taker < 0 && h.matched >= h.at.Nth {
			taker = i
		}
	}
	if taker < 0 {
		return nil
	}
	h := l.holds[taker]
	l.holds = slices.Delete(l.holds, taker, taker+1)
	h.call = call
	if l.locked(call) {
		h.end(fmt.Errorf("%w: %s", ErrLocked, call))
		close(h.taken)
		return nil
	}
	close(h.taken)
	return h
}

// hangUp closes conn, and keeps err unless it is how a connection ends when
// radosgw or the Listener closes it.
func (l *Listener) hangUp(conn net.Conn, err error) {
	_ = conn.Close() //nolint:errcheck // nothing was written since the last answer
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.conns, conn)
	var netErr *net.OpError
	if !errors.Is(err, io.EOF) && !errors.As(err, &netErr) && !errors.Is(err, ErrLimit) && !errors.Is(err, ErrGone) {
		l.broken = append(l.broken, err)
	}
}

// readCall reads one request, five netstrings. A connection that ends between
// two requests is io.EOF, and so is one the library ends since the answer to
// its last request, which was not held, came after the limit.
func readCall(r *bufio.Reader) (Call, error) {
	first, err := r.Peek(1)
	if err != nil {
		return Call{}, err
	}
	if first[0] == 'l' {
		return Call{}, io.EOF
	}
	var fields [5]string
	for i := range fields {
		f, err := readField(r)
		if err != nil {
			return Call{}, fmt.Errorf("reading field %d of a request: %w", i, err)
		}
		fields[i] = f
	}
	c := Call{Form: fields[0], Pool: meta.Pool{Name: fields[1], NS: fields[2]}, Object: fields[3]}
	for step := range strings.SplitSeq(strings.TrimSuffix(fields[4], "\x00"), "\x00") {
		if step != "" {
			c.Steps = append(c.Steps, step)
		}
	}
	return c, nil
}

func readField(r *bufio.Reader) (string, error) {
	size, err := r.ReadString(':')
	if err != nil {
		return "", noEOF(err)
	}
	n, err := strconv.ParseUint(strings.TrimSuffix(size, ":"), 10, 64)
	if err != nil {
		return "", err
	}
	if n > maxField {
		return "", fmt.Errorf("%d bytes, over %d", n, maxField)
	}
	b := make([]byte, n+1)
	if _, err := io.ReadFull(r, b); err != nil {
		return "", noEOF(err)
	}
	if b[n] != ',' {
		return "", fmt.Errorf("%q ends no field", b[n])
	}
	return string(b[:n]), nil
}

// noEOF is err, or io.ErrUnexpectedEOF for the end of a connection inside a
// request.
func noEOF(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}
