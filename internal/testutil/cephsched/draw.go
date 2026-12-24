package cephsched

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"

	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
)

// drawer draws who takes a step.
type drawer interface {
	// next returns one of who, which is sorted and not empty, for the step
	// after done others.
	next(done int, who []string) string
}

// newDrawer draws the seed's way of drawing: an even seed's draws every step
// evenly, an odd one's by rank. Each finds orders the other all but never
// comes to.
func newDrawer(seed uint64, r *rand.Rand) drawer {
	if seed%2 == 0 {
		return even{r}
	}
	return newRanked(r)
}

type even struct{ r *rand.Rand }

func (d even) next(_ int, who []string) string { return who[d.r.IntN(len(who))] }

const (
	// rankDrops is how often a ranked schedule changes who runs, and rankSpan
	// the steps the changes are drawn from.
	rankDrops = 3
	rankSpan  = 60
)

// ranked gives everybody a random rank and always lets the highest run, which
// at a few random steps drops below all others: a long run of one request, cut
// at a point that may be anywhere, which even draws make only by chance.
type ranked struct {
	r     *rand.Rand
	rank  map[string]int
	drops map[int]bool
	low   int
}

func newRanked(r *rand.Rand) *ranked {
	d := &ranked{r: r, rank: map[string]int{}, drops: map[int]bool{}}
	for range rankDrops {
		d.drops[r.IntN(rankSpan)] = true
	}
	return d
}

func (d *ranked) next(done int, who []string) string {
	for _, w := range who {
		if _, ok := d.rank[w]; !ok {
			d.rank[w] = 1 + d.r.IntN(1<<30)
		}
	}
	w := d.top(who)
	if d.drops[done] {
		d.low--
		d.rank[w] = d.low
		w = d.top(who)
	}
	return w
}

func (d *ranked) top(who []string) string {
	return slices.MaxFunc(who, func(a, b string) int { return d.rank[a] - d.rank[b] })
}

// taken is a step as the trace keeps it.
type taken struct {
	what string
	who  string
	// on is what the step works on, "" for one that sends nothing, and writes
	// says whether it changes it.
	on     string
	writes bool
}

func newTaken(st Step) taken {
	t := taken{what: st.String(), who: st.Who}
	if st.Wait == "" {
		t.on = fmt.Sprint(st.Op.Pool, "/", st.Op.OID)
		t.writes = st.Op.Kind != cephtap.KindRead && st.Op.Kind != cephtap.KindList && st.Op.Kind != cephtap.KindListLockers
	}
	return t
}

// order names the order of a schedule's steps up to what cannot make a
// difference: two neighboring steps of different goroutines that work on
// different objects, or only read, can change places. It is the trace's Foata
// normal form, each step at one level above the highest that it must follow.
// A pause may move the clock, so nothing changes places with one.
func order(trace []taken) string {
	var (
		byWho   = map[string]int{}
		written = map[string]int{}
		read    = map[string]int{}
		floor   int
		top     int
		levels  = make([]string, len(trace))
	)
	for i, t := range trace {
		l := max(floor, byWho[t.who])
		pause := t.on == "" && !strings.HasSuffix(t.what, ": "+begins)
		switch {
		case pause:
			l = top
		case t.writes:
			l = max(l, written[t.on], read[t.on])
		case t.on != "":
			l = max(l, written[t.on])
		}
		l++
		byWho[t.who], top = l, max(top, l)
		switch {
		case pause:
			floor = l
		case t.writes:
			written[t.on] = l
		case t.on != "":
			read[t.on] = max(read[t.on], l)
		}
		levels[i] = fmt.Sprintf("%05d %s", l, t.what)
	}
	slices.Sort(levels)
	return strings.Join(levels, "\n")
}
