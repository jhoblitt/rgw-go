package s3

import (
	"net/http"
	"slices"

	"github.com/jhoblitt/rgw-go/internal/cksum"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/op"
)

var (
	SinkOfForTest              = sinkOf
	WriteChunkedXMLForTest     = writeChunkedXML
	DeleteResultElementForTest = deleteResultElement
	ParseCopySourceForTest     = parseCopySource
	ParseDeleteForTest         = parseDelete
	FormatXattrForTest         = formatXattr
	SetChecksumHeadersForTest  = setChecksumHeaders
	SetReadChecksumForTest     = setReadChecksum
	ObjectAttrsChecksumForTest = objectAttrsChecksum
)

// CopyPartChecksumForTest reports whether copyPartChecksum gives c an
// element.
func CopyPartChecksumForTest(c *cksum.Cksum) bool { return copyPartChecksum(c) != nil }

// PartChecksumForTest is the element partChecksum gives c, as a document
// carries it.
func PartChecksumForTest(c *cksum.Cksum) string { return elementText(partChecksum(c)) }

// RequestAttrsForTest is requestAttrs with the generic attrs r's
// configuration names.
func RequestAttrsForTest(r *op.Request, query bool) (map[string][]byte, error) {
	return requestAttrs(r, genericAttrsFor(r.Env.Conf), query)
}

// RouteSetForTest is a routeSet a spec builds.
type RouteSetForTest struct {
	Scope    op.Scope
	Handlers map[string]HandlerFunc
}

// UnitHandlersForTest is the four unit maps NewHandler binds, by the scope
// each map's entries bind to, and the feature route sets.
type UnitHandlersForTest struct {
	Service, Bucket, Object, Multipart map[string]HandlerFunc
	Sets                               []RouteSetForTest
}

// NewHandlerWithForTest is NewHandler over u in place of the units' maps and
// the features' route sets.
func NewHandlerWithForTest(env *op.Env, auth Authenticator, cfg Config, u UnitHandlersForTest) *Handler {
	sets := make([]routeSet, 0, len(u.Sets))
	for _, s := range u.Sets {
		sets = append(sets, routeSet{scope: s.Scope, handlers: s.Handlers})
	}
	return buildHandler(env, auth, cfg, unitHandlers{service: u.Service, bucket: u.Bucket, object: u.Object, multipart: u.Multipart, sets: sets})
}

// BoundRoutesForTest is every route h has a handler for, as scope/name,
// sorted.
func BoundRoutesForTest(h *Handler) []string {
	out := make([]string, 0, len(h.routes))
	for k := range h.routes {
		out = append(out, scopeNames[k.scope]+"/"+k.name)
	}
	slices.Sort(out)
	return out
}

// AddOptionsRowForTest adds to the OPTIONS method at scope a first row that
// dispatches key to name, as a stray dispatch-table row would, and returns
// the function that restores the table.
func AddOptionsRowForTest(scope op.Scope, key, name string) (restore func()) {
	k := methodKey{scope, http.MethodOptions}
	old := table[k]
	table[k] = method{rows: append([]row{{key: key, name: name}}, old.rows...), def: old.def}
	return func() { table[k] = old }
}

// DispatchKeysForTest is the query keys of the dispatch table's rows at rel,
// sorted, by scope and method as in "object PUT". A method without a row at
// rel is left out, and a key two of a method's rows test there is named twice.
func DispatchKeysForTest(rel denc.Release) map[string][]string {
	keys := map[string][]string{}
	for k, m := range table {
		name := scopeNames[k.scope] + " " + k.method
		for _, rw := range m.rows {
			if rw.rel.admits(rel) {
				keys[name] = append(keys[name], rw.key)
			}
		}
		slices.Sort(keys[name])
	}
	return keys
}
