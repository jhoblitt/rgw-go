package policy

import (
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/rgwtext"
)

// actionService is one service's block of actions, from first up to, not
// including, its All.
type actionService struct {
	name       string
	first, all Action
}

// actionServices are the services in action_t order. A service's actions run
// from the previous service's All to its own.
var actionServices = func() []actionService {
	var ss []actionService
	first := Action(0)
	for _, all := range [...]Action{S3All, S3ObjectLambdaAll, IAMAll, STSAll, SNSAll, OrganizationsAll} {
		name, _, _ := strings.Cut(actionNames[all], ":")
		ss = append(ss, actionService{name: name, first: first, all: all})
		first = all + 1
	}
	return ss
}()

// releaseActions are the actions each release knows of each service, in
// actionServices' order, without the All wildcards.
var releaseActions = func() [denc.Tentacle + 1][]ActionSet {
	var known [denc.Tentacle + 1][]ActionSet
	for r := range known {
		for _, svc := range actionServices {
			var s ActionSet
			for a := svc.first; a < svc.all; a++ {
				if Known(a, denc.Release(r)) { //nolint:gosec // r indexes the releases
					s.Set(a)
				}
			}
			known[r] = append(known[r], s)
		}
	}
	return known
}()

// addActions sets in dst the actions of matched that release r knows, and
// reports whether there is one. Then it sets each service's All once every
// action of the service the release knows is in dst.
func addActions(dst *ActionSet, matched ActionSet, r denc.Release) bool {
	found := false
	for i, known := range releaseActions[min(r, denc.Tentacle)] {
		s := matched.Intersect(known)
		found = found || !s.IsZero()
		dst.Union(s)
		if dst.Contains(known) {
			dst.Set(actionServices[i].all)
		}
	}
	return found
}

// actionMatcher finds the actions whose names a pattern matches. It gives
// MatchPolicy's answer for each name, which has one colon, at a cost that
// does not multiply the pattern's length by the number of names: the pattern
// is split, and its service matched, once, and patternWalks remembers the
// two walks of a pattern that no name's length bounds. The other steps of a
// match each use up a byte of the name or end at the pattern's next star, so
// a long pattern without those walks is left after about a name's length.
// Every name is still matched by itself, so a document of short patterns that
// all differ costs the most for each byte (docs/differences.md, "A policy parse
// takes time linear in the document").
type actionMatcher struct {
	service, name patternWalks
}

func newActionMatcher() *actionMatcher {
	return &actionMatcher{service: newPatternWalks(), name: newPatternWalks()}
}

// match returns the actions pattern names, on whichever release.
func (am *actionMatcher) match(pattern string) ActionSet {
	var s ActionSet
	service, name, ok := strings.Cut(pattern, ":")
	if !ok || strings.Contains(name, ":") {
		return s
	}
	am.service.reset()
	am.name.reset()
	sm := fnmatcher{pattern: rgwtext.CString(service), fold: true, walks: &am.service}
	nm := fnmatcher{pattern: rgwtext.CString(name), fold: true, walks: &am.name}
	for _, svc := range actionServices {
		sm.input = svc.name
		if ok := sm.match(); !ok {
			continue
		}
		for a := svc.first; a < svc.all; a++ {
			nm.input = actionNames[a][len(svc.name)+1:]
			if ok := nm.match(); ok {
				s.Set(a)
			}
		}
	}
	return s
}

// patternWalks remembers, while one pattern is matched against many inputs,
// where a bracket expression and a run of stars end. Either may be as long as
// the pattern, and neither depends on more of an input than the byte a
// bracket expression is tested on. Each is walked once for each place it is
// entered at, and for each such byte.
type patternWalks struct {
	classes []classWalk
	stars   []starWalk
	// The walks themselves, which the specs count.
	walkClass func(pattern string, p int, b byte) (next int, ok bool)
	walkStars func(pattern string, p int) int
}

// classWalk is what the bracket expression whose '[' is just before p answers
// for each ASCII byte: where the pattern goes on, classFails, or zero while
// it has not been walked for that byte.
type classWalk struct {
	p    int
	next [utf8.RuneSelf]int
}

const classFails = -1

// starWalk is the end of a run of stars entered at p.
type starWalk struct{ p, end int }

func newPatternWalks() patternWalks {
	return patternWalks{walkClass: walkClass, walkStars: walkStars}
}

// reset forgets one pattern's walks for the next one's.
func (w *patternWalks) reset() {
	w.classes, w.stars = w.classes[:0], w.stars[:0]
}

// class is fnmatcher.bracket on byte b.
func (w *patternWalks) class(pattern string, p int, b byte) (int, bool) {
	if b >= utf8.RuneSelf {
		return w.walkClass(pattern, p, b)
	}
	i := slices.IndexFunc(w.classes, func(c classWalk) bool { return c.p == p })
	if i < 0 {
		i = len(w.classes)
		w.classes = append(w.classes, classWalk{p: p})
	}
	next := &w.classes[i].next[b]
	if *next == 0 {
		*next = classFails
		if end, ok := w.walkClass(pattern, p, b); ok {
			*next = end
		}
	}
	if *next == classFails {
		return 0, false
	}
	return *next, true
}

// starsEnd is the index of the first byte from p on that is not a star.
func (w *patternWalks) starsEnd(pattern string, p int) int {
	for _, s := range w.stars {
		if s.p == p {
			return s.end
		}
	}
	end := w.walkStars(pattern, p)
	w.stars = append(w.stars, starWalk{p: p, end: end})
	return end
}

func walkClass(pattern string, p int, b byte) (int, bool) {
	m := fnmatcher{pattern: pattern, input: string([]byte{b}), fold: true}
	next, ok := m.bracket(p, 0)
	if !ok {
		return 0, false
	}
	return next, true
}

func walkStars(pattern string, p int) int {
	for p < len(pattern) && pattern[p] == '*' {
		p++
	}
	return p
}

// actionPatterns is a parse's Action and NotAction patterns: what each
// matched, so that one the document repeats is matched once. It lives as long
// as the parse, and holds no more entries than the document has patterns.
type actionPatterns struct {
	match func(pattern string) ActionSet
	held  map[string]ActionSet
}

// add is MatchAction.
func (ps *actionPatterns) add(dst *ActionSet, pattern string, r denc.Release) bool {
	s, ok := ps.held[pattern]
	if !ok {
		if ps.held == nil {
			ps.held = make(map[string]ActionSet)
		}
		s = ps.match(pattern)
		ps.held[pattern] = s
	}
	return addActions(dst, s, r)
}
