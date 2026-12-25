package op_test

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

// multiDelete records what a DeleteObjects hands its handler.
type multiDelete struct {
	mu       sync.Mutex
	events   []string
	statuses []error
	results  []op.DeleteResult
	parsed   int
}

func (m *multiDelete) record(event string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = append(m.events, event)
}

// reported is how many results the response holds.
func (m *multiDelete) reported() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.results)
}

// op returns a DeleteObjects whose Parse returns entries and err.
func (m *multiDelete) op(entries []op.DeleteObjectsEntry, err error) *op.DeleteObjects {
	return &op.DeleteObjects{
		Parse: func(body []byte) ([]op.DeleteObjectsEntry, error) {
			m.mu.Lock()
			m.parsed++
			m.mu.Unlock()
			m.record("parse " + string(body))
			return entries, err
		},
		Status: func(err error) {
			m.mu.Lock()
			m.statuses = append(m.statuses, err)
			m.mu.Unlock()
			m.record("status")
		},
		Begin: func() error {
			m.record("begin")
			return nil
		},
		Result: func(res op.DeleteResult) {
			m.mu.Lock()
			m.results = append(m.results, res)
			m.mu.Unlock()
			m.record("result")
		},
	}
}

func entriesOf(names ...string) []op.DeleteObjectsEntry {
	es := make([]op.DeleteObjectsEntry, len(names))
	for i, n := range names {
		es[i] = op.DeleteObjectsEntry{Key: meta.ObjKey{Name: n}}
	}
	return es
}

// multiReq is alice's POST ?delete on plain carrying body with a
// Content-Length header.
func (f *writeFixture) multiReq(body string) *op.Request {
	r := f.req(http.MethodPost, "plain", "")
	r.Body = strings.NewReader(body)
	r.ContentLength = int64(len(body))
	r.Header.Set("Content-Length", strconv.Itoa(len(body)))
	return r
}

// errByKey is each result's error keyed by its key's name.
func errByKey(results []op.DeleteResult) map[string]error {
	m := map[string]error{}
	for _, res := range results {
		m[res.Key.Name] = res.Err
	}
	return m
}

var _ = Describe("DeleteObjects", storeless.Spec, func() {
	It("is radosgw's multi_object_delete, a delete", func() {
		o := &op.DeleteObjects{}
		Expect(o.Name()).To(Equal("multi_object_delete"))
		Expect(o.Action()).To(Equal(policy.S3DeleteObject))
		Expect(o.OpMask()).To(Equal(op.OpTypeDelete))
	})
	It("bounds the update by 30 seconds once the request's context is over", func() {
		Expect(op.SkippedUpdateGraceForTest).To(Equal(30 * time.Second))
	})
})
