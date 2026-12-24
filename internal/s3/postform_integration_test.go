//go:build integration

package s3

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// wireForm is a form as a client sends it.
type wireForm struct {
	name, body string
	// extra is how much longer than body the Content-Length says it is. The
	// client then ends its half of the connection, or with hold sends no more.
	extra int
	hold  bool
	// refusal is nil for a form that is taken, whose file is stored, and for one
	// whose client stops, which the frontend's deadline answers.
	refusal *op.Error
	stored  string
}

const wireChunk = 4 << 20 // rgw_max_chunk_size

func wireForms() []wireForm {
	const head = "--B\r\nContent-Disposition: form-data; name=\"key\"\r\n\r\nk\r\n" +
		"--B\r\nContent-Disposition: form-data; name=\"file\"; filename=\"f\"\r\n\r\n"
	const end = "\r\n--B--\r\n"
	later := func(n int) string {
		return "\r\n--B\r\nContent-Disposition: form-data; name=\"x\"\r\n\r\n" + strings.Repeat("y", n)
	}
	big := strings.Repeat("0123456789abcde\n", 9<<16) // 9 MiB
	return []wireForm{
		{name: "cut in the file", body: head + "data", extra: 100, refusal: op.ErrRequestTimeout},
		{name: "that ends in the file", body: head + "data", refusal: op.ErrInvalidArgument},
		{name: "that ends in the delimiter", body: head + "data\r\n--B", refusal: op.ErrInvalidArgument},
		{name: "that ends after a part's delimiter", body: head + "data\r\n--B\r\n", refusal: op.ErrInvalidArgument},
		{name: "that ends in a later part", body: head + "data" + later(10), refusal: op.ErrInvalidArgument},
		{name: "that stops in the file", body: head + "data", extra: 100, hold: true},
		{name: "that stops in a later part", body: head + "data" + later(10), extra: 100, hold: true},
		{name: "with a malformed close", body: head + "data\r\n--B--x\r\n", refusal: op.ErrInvalidArgument},
		{name: "longer than its Content-Length", body: head + "data" + end, extra: -10, refusal: op.ErrInvalidArgument},
		{name: "of 9 MiB cut in the file", body: head + big, extra: 100, refusal: op.ErrRequestTimeout},
		{name: "of 9 MiB that stops in the file", body: head + big, extra: 100, hold: true},
		{name: "of 9 MiB with a later part too long", body: head + big + later(wireChunk+1) + end, refusal: op.ErrInvalidArgument},
		{name: "of one chunk that ends in the file", body: head + big[:wireChunk], refusal: op.ErrInvalidArgument},
		{name: "of one chunk with a malformed close", body: head + big[:wireChunk] + "\r\n--B--x\r\n", refusal: op.ErrInvalidArgument},
		{name: "cut after its close", body: head + "data" + end, extra: 100, stored: "data"},
		{name: "of one chunk", body: head + big[:wireChunk] + end, stored: big[:wireChunk]},
		{name: "of 9 MiB with a later part", body: head + big + later(10) + end, stored: big},
	}
}

// The op's own cluster specs hand it a form made in memory. Here the form
// reader takes it from a connection.
var _ = Describe("a POST object's form over a connection", cephtest.CheckCluster, func() {
	DescribeTable("replaces the object by a whole file, and leaves it and nothing else for one that is not",
		func(ctx SpecContext, compressed, versioned bool) {
			site := cephsite.Stage(ctx, cephsite.Config{})
			if compressed {
				site.EditZone("default", func(p *meta.ZoneParams) {
					classes, zlib := p.PlacementPools["default-placement"].StorageClasses, "zlib"
					class := classes[meta.StorageClassStandard]
					class.CompressionType = &zlib
					classes[meta.StorageClassStandard] = class
				})
			}
			store, err := site.Open(ctx, nil, driver.Options{})
			Expect(err).NotTo(HaveOccurred())
			srv := newWireServer(store)
			for i, form := range wireForms() {
				rec := store.AddBucket("b"+strconv.Itoa(i), wireOwner().Owner, func(rec *op.BucketRecord) {
					p, err := acl.Canned(wireOwner().ACLOwner(), wireOwner().ACLOwner(), "public-read-write")
					Expect(err).NotTo(HaveOccurred())
					enc := denc.NewEncoder()
					p.Encode(enc, store.Release())
					rec.Attrs[meta.AttrACL] = enc.Bytes()
					if versioned {
						rec.Info.Flags |= meta.BucketVersioned
					}
				})
				key := meta.ObjKey{Name: "k"}
				store.AddObject(rec, key, "before", op.PutParams{})
				pool, ns, _ := store.Head(rec, key)
				objects := func() []string { return slices.Sorted(maps.Keys(store.Site.Objects(pool, ns))) }
				before := objects()

				err := srv.post(ctx, rec.Info.Bucket.Name, form)
				store.Settle(rec)
				want, entries := "before", 1
				if form.stored != "" {
					Expect(err).NotTo(HaveOccurred(), "a form %s", form.name)
					want = form.stored
					if versioned {
						entries = 2
					}
				} else {
					Expect(err).To(HaveOccurred(), "a form %s", form.name)
					if form.refusal != nil {
						Expect(err).To(MatchError(form.refusal), "a form %s", form.name)
					}
					Expect(objects()).To(Equal(before), "a form %s", form.name)
				}
				listed, err := store.ListObjects(ctx, rec, op.ListObjectsParams{ListVersions: true, MaxKeys: 100})
				Expect(err).NotTo(HaveOccurred())
				Expect(listed.Entries).To(HaveLen(entries), "a form %s", form.name)
				st, err := store.StatObject(ctx, rec, key)
				Expect(err).NotTo(HaveOccurred())
				var data strings.Builder
				Expect(store.ReadObject(ctx, st, op.ByteRange{Length: uint64(len(want))}, &data)).To(Succeed())
				Expect(sha256.Sum256([]byte(data.String()))).To(Equal(sha256.Sum256([]byte(want))), "a form %s: %d bytes read back", form.name, data.Len())
			}
		},
		Entry("stored as it is", false, false),
		Entry("compressed", true, false),
		Entry("in a versioned bucket", false, true),
	)
})

func wireOwner() op.Identity {
	u := meta.UserInfo{UserID: meta.UserID{ID: "alice"}, DisplayName: "ALICE", OpMask: op.OpTypeAll}
	return op.Identity{User: &u, Owner: meta.UserOwner(u.UserID), OpMask: op.OpTypeAll}
}

// wireServer answers a form with the op alone, whose verdict it keeps.
type wireServer struct {
	addr     string
	verdicts chan error
}

func newWireServer(store *cephsite.Store) *wireServer {
	GinkgoHelper()
	s := &wireServer{verdicts: make(chan error, 1)}
	env := *store.Env()
	env.Metrics, env.Now = op.NopMetrics{}, time.Now
	env.Conf = cephconf.NewOptions(cephconf.MapGetter{"rgw_max_put_size": "5368709120"})
	env.Authz = authz.New(authz.DefaultConfig(store.Release()))
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r := &op.Request{
			ID: "tx-" + req.URL.Path[1:], Method: req.Method, Bucket: req.URL.Path[1:], Header: req.Header, Query: req.URL.Query(),
			ContentLength: req.ContentLength, Identity: op.Anonymous(), AuthRoute: op.RouteAnonymous, Env: &env,
		}
		s.verdicts <- op.Run(req.Context(), wireOp(req), r)
		w.WriteHeader(http.StatusNoContent)
	}))
	srv.Config.ReadTimeout = time.Second // how long a client that stops is waited for
	srv.Start()
	DeferCleanup(srv.Close)
	s.addr = srv.Listener.Addr().String()
	return s
}

func wireOp(req *http.Request) *op.PostObject {
	return &op.PostObject{
		Form: func(context.Context) (*op.PostForm, error) {
			fr, err := newFormReader(req.Body, req.Header.Get("Content-Type"), wireChunk)
			if err != nil {
				return nil, err
			}
			fields, file, err := fr.Fields()
			if err != nil {
				return nil, err
			}
			return &op.PostForm{Fields: fields.All(), Filename: file.Filename, File: file, Drain: fr.Drain}, nil
		},
		AskedEncryption: func(*op.Request) (asked, sent map[string]string) { return nil, nil },
	}
}

// post sends the form and returns the op's verdict.
func (s *wireServer) post(ctx context.Context, bucket string, form wireForm) error {
	GinkgoHelper()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", s.addr)
	Expect(err).NotTo(HaveOccurred())
	sent := make(chan struct{})
	defer func() {
		Expect(conn.Close()).To(Succeed())
		<-sent
	}()
	go func() {
		defer close(sent)
		_, err := fmt.Fprintf(conn, "POST /%s HTTP/1.1\r\nHost: x\r\nContent-Type: multipart/form-data; boundary=B\r\nContent-Length: %d\r\n\r\n",
			bucket, len(form.body)+form.extra)
		if err == nil {
			_, err = io.WriteString(conn, form.body)
		}
		if tcp, ok := conn.(*net.TCPConn); err == nil && ok && form.extra > 0 && !form.hold {
			err = tcp.CloseWrite()
		}
		if err != nil {
			// The server may answer, and close, before it has read the whole form.
			GinkgoLogr.Info("sending a form", "form", form.name, "error", err.Error())
		}
	}()
	select {
	case err := <-s.verdicts:
		return err
	case <-ctx.Done():
		Fail("no verdict on a form " + form.name)
		return nil
	}
}
