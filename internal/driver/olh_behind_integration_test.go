//go:build integration

package driver_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/radosclient/goceph"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
)

const behindBucket = "behind"

// behind is a versioned bucket that rgw-go, on a connection of its own, and a
// real radosgw both serve.
type behind struct {
	site   rgwpause.Site
	tap    *cephtap.Tap
	s      *driver.Store
	other  *driver.Store // a second rgw-go, which tap does not see
	beside *cephtap.Tap  // other's
	gw     *rgwpause.Gateway
	client *s3.Client
	rec    *op.BucketRecord
	owner  meta.Owner
	index  meta.Pool
	data   meta.Pool
	extra  meta.Pool // of the uploads' meta objects
}

func newBehind(ctx context.Context) *behind {
	GinkgoHelper()
	site := cephsite.New(ctx, cephsite.Config{})
	info := meta.NewUserInfo()
	info.UserID, info.DisplayName = meta.UserID{ID: "alice"}, "Alice"
	info.AccessKeys = map[string]meta.AccessKey{"ALICE": {ID: "ALICE", Secret: "secret", Active: true}}
	site.AddUser(info)

	placement := site.ZoneParams().PlacementPools["default-placement"]
	b := &behind{site: site, owner: meta.UserOwner(info.UserID), index: placement.IndexPool, extra: placement.DataExtraPool, data: *placement.StorageClasses[meta.StorageClassStandard].DataPool}
	open := func() (*cephtap.Tap, *driver.Store) {
		GinkgoHelper()
		conf := cephlink.Config()
		conf.Args = site.Args()
		conn, err := goceph.Connect(ctx, conf)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(conn.Close()).To(Succeed()) })
		tap := cephtap.New(conn)
		s, err := driver.Open(ctx, tap, cephconf.NewOptions(conn), driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(s.Close()).To(Succeed()) })
		return tap, s
	}
	b.tap, b.s = open()
	b.beside, b.other = open()

	zg := b.s.ZoneGroup()
	var err error
	b.rec, err = b.s.CreateBucket(ctx, op.CreateBucketParams{
		Name: behindBucket, Owner: b.owner, Zonegroup: zg.ID, Placement: zg.DefaultPlacement, Attrs: b.attrs(), Exclusive: true,
	})
	Expect(err).NotTo(HaveOccurred())
	b.rec.Info.Flags |= meta.BucketVersioned
	Expect(b.s.PutBucketInfo(ctx, b.rec)).To(Succeed())
	b.rec, err = b.s.GetBucket(ctx, "", behindBucket)
	Expect(err).NotTo(HaveOccurred())

	b.gw = rgwpause.Start(ctx, site)
	b.client = cephtest.S3Client(b.gw.URL, "ALICE", "secret")
	return b
}

func (b *behind) attrs() map[string][]byte {
	return map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(b.owner, "Alice"))}
}

// put is a PUT of a version, whose body is its id, through s.
func (b *behind) put(ctx context.Context, s *driver.Store, name, instance string, p op.PutParams) error {
	p.Attrs, p.Size = b.attrs(), int64(len(instance))
	_, err := s.PutObject(ctx, b.rec, meta.ObjKey{Name: name, Instance: instance}, strings.NewReader(instance), p)
	settle(s)
	return err
}

// writeOn is a write through s: of a version, or with no instance of a delete
// marker. It returns what name is then to read as.
func (b *behind) writeOn(ctx context.Context, s *driver.Store, name, instance string) (reads string, err error) {
	if instance != "" {
		return instance, b.put(ctx, s, name, instance, op.PutParams{})
	}
	_, err = s.DeleteObject(ctx, b.rec, meta.ObjKey{Name: name}, op.DeleteParams{MarkerOwner: b.owner})
	settle(s)
	return "404", err
}

func (b *behind) write(ctx context.Context, name, instance string) string {
	GinkgoHelper()
	reads, err := b.writeOn(ctx, b.s, name, instance)
	Expect(err).NotTo(HaveOccurred())
	return reads
}

// radosgwPut is radosgw's PUT of name, and the id of its version.
func (b *behind) radosgwPut(ctx context.Context, name string) (string, error) {
	out, err := b.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(behindBucket), Key: aws.String(name), Body: strings.NewReader("radosgw")})
	if err != nil {
		return "", err
	}
	return aws.ToString(out.VersionId), nil
}

// lose leaves name as a radosgw whose removal of its OLH head failed does: the
// head with the olh.ver it had, and no OLH entry. The versions are linked
// first, and with last all are deleted, the last of whose head removal the
// client then refuses. The clear is the request that radosgw sends next. With
// unread it lands before the last version's writer has replayed its link.
func (b *behind) lose(ctx context.Context, name string, l loss) {
	GinkgoHelper()
	for i, v := range l.versions {
		b.s.StopAfterOLHLinkForTest(l.unread && i == len(l.versions)-1)
		b.write(ctx, name, v)
	}
	b.s.StopAfterOLHLinkForTest(false)
	if l.last {
		for _, v := range l.versions[:len(l.versions)-1] {
			_, err := b.s.DeleteObject(ctx, b.rec, meta.ObjKey{Name: name, Instance: v}, op.DeleteParams{})
			Expect(err).NotTo(HaveOccurred())
		}
		removal := b.tap.On(cephtap.Writes, cephtap.Calls("obj_check_attrs_prefix"), cephtap.Has[*radosclient.RemoveStep]).Refuse(cephtap.EIO)
		_, err := b.s.DeleteObject(ctx, b.rec, meta.ObjKey{Name: name, Instance: l.versions[len(l.versions)-1]}, op.DeleteParams{})
		Expect(err).NotTo(HaveOccurred())
		Expect(removal.Hits()).To(Equal(1))
		settle(b.s)
	}
	Expect(b.s.ClearOLHIndexForTest(ctx, b.rec, meta.ObjKey{Name: name})).To(Succeed())
}

// current is what name reads as through each gateway: the version's id, or
// "404". radosgw reads first, on the head as the writes left it.
func (b *behind) current(ctx context.Context, name string) []string {
	GinkgoHelper()
	return []string{b.radosgwReads(ctx, name), b.rgwGoReads(ctx, name)}
}

func (b *behind) radosgwReads(ctx context.Context, name string) string {
	GinkgoHelper()
	out, err := b.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(behindBucket), Key: aws.String(name)})
	if api, ok := errors.AsType[smithy.APIError](err); ok && api.ErrorCode() == "NotFound" {
		return "404"
	}
	Expect(err).NotTo(HaveOccurred())
	return aws.ToString(out.VersionId)
}

func (b *behind) rgwGoReads(ctx context.Context, name string) string {
	GinkgoHelper()
	return b.readsOn(ctx, b.other, name)
}

func (b *behind) readsOn(ctx context.Context, s *driver.Store, name string) string {
	GinkgoHelper()
	st, err := s.StatObject(ctx, b.rec, meta.ObjKey{Name: name})
	Expect(err).NotTo(HaveOccurred())
	if !st.Exists {
		return "404"
	}
	return st.Key.Instance
}

// behindHead leaves name with its OLH entry behind its head: lost, then written
// by radosgw. It returns the id of radosgw's version.
func (b *behind) behindHead(ctx context.Context, name string, l loss) string {
	GinkgoHelper()
	b.lose(ctx, name, l)
	id, err := b.radosgwPut(ctx, name)
	Expect(err).NotTo(HaveOccurred())
	return id
}

// deep is a key whose olh.ver is far above the epoch its entry starts again at,
// and whose head names a version no later write's id sorts before.
var deep = loss{versions: []string{"+0", "+1", "+2", "+3", "+4", "+5"}}

// upload is an upload of name with one part, by its id, and what completes it as
// instance.
func (b *behind) upload(ctx context.Context, name string) (id string, complete func(instance string) error) {
	GinkgoHelper()
	key := meta.ObjKey{Name: name}
	up, err := b.s.CreateUpload(ctx, b.rec, key, op.UploadParams{Owner: b.owner, Placement: b.rec.Info.PlacementRule, Attrs: b.attrs()})
	Expect(err).NotTo(HaveOccurred())
	part, err := b.s.PutPart(ctx, up, 1, strings.NewReader("part"), op.PutParams{Size: 4})
	Expect(err).NotTo(HaveOccurred())
	return up.ID, func(instance string) error {
		u, cerr := b.s.GetUpload(ctx, b.rec, key, up.ID)
		if cerr != nil {
			return cerr
		}
		u.Key.Instance = instance
		_, cerr = b.s.Complete(ctx, u, []op.CompletePart{{Number: 1, ETag: part.ETag}})
		settle(b.s)
		return cerr
	}
}

// edit writes w to the object oid of a pool of the site.
func (b *behind) edit(ctx context.Context, at meta.Pool, oid string, w *radosclient.WriteOp) {
	GinkgoHelper()
	p, err := b.beside.Direct.Pool(ctx, at.Name, at.NS)
	Expect(err).NotTo(HaveOccurred())
	_, err = p.Write(ctx, oid, w, radosclient.OpFlagNone)
	Expect(err).NotTo(HaveOccurred())
}

// versions are the versions b.other lists of name.
func (b *behind) versions(ctx context.Context, name string) []op.ObjectEntry {
	GinkgoHelper()
	res, err := b.other.ListObjects(ctx, b.rec, op.ListObjectsParams{Prefix: name, MaxKeys: 100, ListVersions: true})
	Expect(err).NotTo(HaveOccurred())
	return res.Entries
}

// sent names the requests b.s sends to the bucket's index and data for f: the
// class methods called, or the kind of a request that calls none.
func (b *behind) sent(f func()) []string {
	log := b.tap.Record(b.toBucket)
	f()
	var out []string
	for _, o := range log.Ops() {
		what := []string{string(o.Kind)}
		for _, st := range o.Steps() {
			if x, ok := st.(*radosclient.ExecStep); ok && x.Method != "guard_bucket_resharding" {
				what = append(what, x.Method)
			}
		}
		out = append(out, strings.Join(what, " "))
	}
	log.Clear()
	return out
}

func (b *behind) toBucket(o cephtap.Op) bool { return o.Pool == b.index || o.Pool == b.data }

// losses are the keys a clear leaves without an OLH entry, by the ids of the
// versions each held: their ids sort before every id radosgw makes, or after,
// since a replay compares ids where epochs do not decide.
func losses() map[string]loss {
	out := map[string]loss{}
	for at, id := range map[string]string{"before": "+", "after": "~"} {
		out["its one version deleted, "+at] = loss{versions: []string{id + "m"}, last: true}
		for n := 1; n <= 5; n += 2 {
			l := loss{}
			for i := range n {
				l.versions = append(l.versions, fmt.Sprintf("%s%d", id, i))
			}
			out[fmt.Sprintf("%d listed, %s", n, at)] = l
		}
		out["listed above olh.ver, "+at] = loss{versions: []string{id + "0", id + "1"}, unread: true}
	}
	return out
}

type loss struct {
	versions []string
	last     bool // every version was deleted
	unread   bool // the last version's link was never replayed
}

// writes are rgw-go's: ids before and after every other, and a delete marker.
var writes = map[string]string{"an id sorting first": "!", "an id sorting last": "~~", "a delete marker": ""}

var _ = Describe("a write to a key whose OLH entry was lost and a radosgw wrote first", cephtest.CheckCluster, func() {
	It("reads as written", func(ctx SpecContext) {
		b := newBehind(ctx)
		var wrong []string
		for lost, l := range losses() {
			for what, instance := range writes {
				name := lost + ", " + what
				b.behindHead(ctx, name, l)
				// Each write after the first, the last by radosgw, reads as written too.
				for range 2 {
					want := b.write(ctx, name, instance)
					if got := b.current(ctx, name); got[0] != want || got[1] != want {
						wrong = append(wrong, name+": "+want+" reads as "+strings.Join(got, " and "))
					}
					if instance != "" {
						instance += "2"
					}
				}
				want, err := b.radosgwPut(ctx, name)
				Expect(err).NotTo(HaveOccurred())
				if got := b.current(ctx, name); got[0] != want || got[1] != want {
					wrong = append(wrong, name+": then radosgw's "+want+" reads as "+strings.Join(got, " and "))
				}
			}
		}
		Expect(wrong).To(BeEmpty())
	})

	It("reads as written whichever request of radosgw's first write it overtakes", func(ctx SpecContext) {
		b := newBehind(ctx)
		b.lose(ctx, "first", deep)
		from := len(b.gw.Calls())
		_, err := b.radosgwPut(ctx, "first")
		Expect(err).NotTo(HaveOccurred())
		calls := slices.DeleteFunc(b.gw.Calls()[from:], func(c rgwpause.Call) bool { return c.Pool != b.index && c.Pool != b.data })
		Expect(len(calls)).To(BeNumerically(">", 5))
		linked := false
		var wrong []string
		for i, c := range calls {
			nth := 0
			for _, before := range calls[:i+1] {
				if before.Pool == c.Pool {
					nth++
				}
			}
			for _, instance := range []string{"~~", ""} {
				name := fmt.Sprintf("held at %d, %q", i, instance)
				b.lose(ctx, name, deep)
				h := b.gw.Hold(rgwpause.At{Pool: c.Pool, Nth: nth})
				type put struct {
					id  string
					err error
				}
				done := make(chan put, 1)
				go func() {
					id, perr := b.radosgwPut(ctx, name)
					done <- put{id, perr}
				}()
				_, err := h.Reached(ctx)
				Expect(err).NotTo(HaveOccurred(), "%d, %s", i, c)
				want := b.write(ctx, name, instance)
				if got := b.rgwGoReads(ctx, name); got != want {
					wrong = append(wrong, fmt.Sprintf("%s, before %s: %s reads as %s", name, c, want, got))
				}
				Expect(h.Release()).To(Succeed())
				var rgw put
				Eventually(done).WithContext(ctx).WithTimeout(30 * time.Second).Should(Receive(&rgw))
				Expect(rgw.err).NotTo(HaveOccurred())
				if !linked {
					want = rgw.id // its link comes last
				}
				if got := b.current(ctx, name); got[0] != want || got[1] != want {
					wrong = append(wrong, fmt.Sprintf("%s, after %s: %s reads as %s", name, c, want, strings.Join(got, " and ")))
				}
			}
			linked = linked || c.Has("exec rgw.bucket_link_olh")
		}
		Expect(linked).To(BeTrue())
		Expect(wrong).To(BeEmpty())
	})

	It("reads as written, or as a write beside it, whatever lands before each of its requests", func(ctx SpecContext) {
		b := newBehind(ctx)
		const mine, theirs = "~~", "~~~"
		beside := map[string]func(ctx context.Context, name string) (string, error){
			"rgw-go's PUT":    func(ctx context.Context, name string) (string, error) { return b.writeOn(ctx, b.other, name, theirs) },
			"rgw-go's delete": func(ctx context.Context, name string) (string, error) { return b.writeOn(ctx, b.other, name, "") },
			"radosgw's PUT":   b.radosgwPut,
			"rgw-go's GET":    func(ctx context.Context, name string) (string, error) { b.rgwGoReads(ctx, name); return "", nil },
			"radosgw's GET":   func(ctx context.Context, name string) (string, error) { b.radosgwReads(ctx, name); return "", nil },
		}
		var wrong []string
		steps := 0
		for what, act := range beside {
			for _, instance := range []string{mine, ""} {
				for k := 0; ; k++ {
					name := fmt.Sprintf("%s at %d, %q", what, k, instance)
					b.behindHead(ctx, name, deep)
					var other string
					var oerr error
					at := b.tap.On(b.toBucket).Skip(k).MayTakeNone().Before(func(ctx context.Context, _ cephtap.Op) { other, oerr = act(ctx, name) }).Send()
					want := b.write(ctx, name, instance)
					at.Disarm()
					Expect(oerr).NotTo(HaveOccurred(), name)
					got := b.current(ctx, name)
					if got[0] != got[1] || got[0] != want && (other == "" || got[0] != other) {
						wrong = append(wrong, fmt.Sprintf("%s: %s reads as %s, beside %s", name, want, strings.Join(got, " and "), other))
					}
					if at.Hits() == 0 {
						steps = max(steps, k)
						break
					}
				}
			}
		}
		Expect(steps).To(BeNumerically(">", 15))
		Expect(wrong).To(BeEmpty())
	})

	It("leaves a version deleted by its id between any two of its requests deleted", func(ctx SpecContext) {
		b := newBehind(ctx)
		took := 0
		for k := 0; ; k++ {
			name := fmt.Sprintf("deleted at %d", k)
			b.behindHead(ctx, name, deep)
			key, was := meta.ObjKey{Name: name, Instance: "~~"}, false
			at := b.tap.On(b.toBucket).Skip(k).MayTakeNone().Before(func(ctx context.Context, _ cephtap.Op) {
				defer GinkgoRecover()
				st, err := b.other.StatObject(ctx, b.rec, key)
				Expect(err).NotTo(HaveOccurred())
				if was = st.Exists; was {
					_, err = b.other.DeleteObject(ctx, b.rec, key, op.DeleteParams{})
					Expect(err).NotTo(HaveOccurred())
				}
			}).Send()
			Expect(b.put(ctx, b.s, name, key.Instance, op.PutParams{})).To(Succeed(), name)
			at.Disarm()
			st, err := b.other.StatObject(ctx, b.rec, key)
			Expect(err).NotTo(HaveOccurred())
			Expect(st.Exists).To(Equal(!was), name)
			listed := slices.ContainsFunc(b.versions(ctx, name), func(e op.ObjectEntry) bool { return e.Key == key })
			Expect(listed).To(Equal(!was), name)
			reads := Equal(key.Instance)
			if was {
				reads = Not(reads)
			}
			Expect(b.radosgwReads(ctx, name)).To(reads, name)
			if was {
				took++
			}
			if at.Hits() == 0 {
				break
			}
		}
		Expect(took).To(BeNumerically(">", 5))
	})

	It("follows a PUT that radosgw itself then reads as 404", func(ctx SpecContext) {
		b := newBehind(ctx)
		b.behindHead(ctx, "k", deep)
		Expect(b.radosgwReads(ctx, "k")).To(Equal("404"))
	})

	It("fails when its second link does, and the next write reads as written", func(ctx SpecContext) {
		b := newBehind(ctx)
		b.behindHead(ctx, "k", deep)
		b.tap.On(cephtap.Writes, cephtap.Calls("bucket_link_olh")).Skip(1).Refuse(cephtap.EIO)
		Expect(b.put(ctx, b.s, "k", "~~", op.PutParams{})).NotTo(Succeed())
		want := b.write(ctx, "k", "~~~")
		Expect(b.current(ctx, "k")).To(HaveEach(want))
	})

	It("reads as deleted once a DeleteObjects has named the key and then a version of it", func(ctx SpecContext) {
		b := newBehind(ctx)
		b.behindHead(ctx, "k", deep)
		for _, p := range []struct {
			instance string
			skip     bool
		}{{"", true}, {"+0", false}} {
			_, err := b.s.DeleteObject(ctx, b.rec, meta.ObjKey{Name: "k", Instance: p.instance}, op.DeleteParams{MarkerOwner: b.owner, SkipOLHUpdate: p.skip})
			Expect(err).NotTo(HaveOccurred())
			settle(b.s)
		}
		Expect(b.current(ctx, "k")).To(HaveEach("404"))
		st, err := b.s.StatObject(ctx, b.rec, meta.ObjKey{Name: "k", Instance: "+0"})
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Exists).To(BeFalse())
	})

	It("leaves a version whose delete by its id is under way deleted", func(ctx SpecContext) {
		b := newBehind(ctx)
		// The head names a version that is gone, so that the entry names another
		// once the delete has unlinked the new one.
		b.behindHead(ctx, "k", loss{versions: deep.versions, last: true})
		key := meta.ObjKey{Name: "k", Instance: "~~"}
		gate := b.beside.On(cephtap.Writes, cephtap.In(b.data), cephtap.Calls("obj_remove")).Hold()
		deleted := make(chan error, 1)
		b.tap.On(cephtap.Reads, cephtap.Calls("bi_get")).Before(func(ctx context.Context, _ cephtap.Op) {
			defer GinkgoRecover()
			go func() {
				_, err := b.other.DeleteObject(ctx, b.rec, key, op.DeleteParams{})
				deleted <- err
			}()
			gate.Next(ctx)
		}).Send()
		links := b.tap.Record(cephtap.Writes, cephtap.Calls("bucket_link_olh"))
		Expect(b.put(ctx, b.s, key.Name, key.Instance, op.PutParams{})).To(Succeed())
		gate.Open()
		Expect(links.Ops()).To(HaveLen(1), "the deleted version is not linked again")
		Eventually(deleted).WithContext(ctx).WithTimeout(30 * time.Second).Should(Receive(BeNil()))
		Expect(b.versions(ctx, "k")).NotTo(ContainElement(HaveField("Key", key)))
		Expect(b.current(ctx, "k")).NotTo(ContainElement("~~"))
	})

	It("lists its delete marker as one on any other key", func(ctx SpecContext) {
		b := newBehind(ctx)
		b.write(ctx, "whole", "+0")
		b.behindHead(ctx, "behind", deep)
		latest := func(name string) op.ObjectEntry {
			GinkgoHelper()
			b.write(ctx, name, "")
			for _, e := range b.versions(ctx, name) {
				if e.IsLatest {
					return e
				}
			}
			Fail("no latest version of " + name)
			return op.ObjectEntry{}
		}
		whole, behind := latest("whole"), latest("behind")
		Expect(whole.DeleteMarker).To(BeTrue())
		Expect(whole.Owner).To(Equal(b.owner))
		Expect(behind.DeleteMarker).To(BeTrue())
		Expect(behind.Owner).To(Equal(b.owner))
		for _, name := range []string{"whole", "behind"} {
			st, err := b.other.StatObject(ctx, b.rec, meta.ObjKey{Name: name})
			Expect(err).NotTo(HaveOccurred())
			Expect(st.DeleteMarker).To(BeTrue(), name)
		}
	})

	It("gives way to a null version linked after it", func(ctx SpecContext) {
		b := newBehind(ctx)
		b.behindHead(ctx, "k", deep)
		suspended := *b.rec
		suspended.Info.Flags |= meta.BucketVersionsSuspended
		b.tap.On(cephtap.Reads, cephtap.Calls("bucket_read_olh_log")).Before(func(ctx context.Context, _ cephtap.Op) {
			defer GinkgoRecover()
			b.other.StopAfterOLHLinkForTest(true)
			defer b.other.StopAfterOLHLinkForTest(false)
			_, err := b.other.PutObject(ctx, &suspended, meta.ObjKey{Name: "k"}, strings.NewReader("null"), op.PutParams{Attrs: b.attrs(), Size: 4})
			Expect(err).NotTo(HaveOccurred())
			settle(b.other)
		}).Send()
		Expect(b.put(ctx, b.s, "k", "~~", op.PutParams{})).To(Succeed())
		Expect(b.rgwGoReads(ctx, "k")).To(BeElementOf("", "null"))
	})

	It("goes above a radosgw's write linked between its two links", func(ctx SpecContext) {
		b := newBehind(ctx)
		b.behindHead(ctx, "k", deep)
		var between string
		b.tap.On(cephtap.Writes, cephtap.Calls("bucket_link_olh")).Skip(1).Before(func(ctx context.Context, _ cephtap.Op) {
			defer GinkgoRecover()
			var err error
			between, err = b.radosgwPut(ctx, "k")
			Expect(err).NotTo(HaveOccurred())
		}).Send()
		Expect(b.put(ctx, b.s, "k", "~~", op.PutParams{})).To(Succeed())
		Expect(between).NotTo(BeEmpty())
		Expect(b.current(ctx, "k")).To(HaveEach("~~"))
	})

	Describe("under a condition", func() {
		// settled is a key whose radosgw write left no modification pending on the
		// head, as once it has expired: with one, a conditional write replays the
		// log before it links, which brings olh.ver down to the entry.
		settled := func(ctx context.Context, b *behind, name string) (etag string) {
			GinkgoHelper()
			b.behindHead(ctx, name, deep)
			Expect(b.s.DropOLHPendingForTest(ctx, b.rec, meta.ObjKey{Name: name})).To(Succeed())
			st, err := b.other.StatObject(ctx, b.rec, meta.ObjKey{Name: name})
			Expect(err).NotTo(HaveOccurred())
			Expect(st.Key.Instance).To(Equal("+5"))
			return string(st.Attrs[meta.AttrETag])
		}

		It("reads as written when the condition holds", func(ctx SpecContext) {
			b := newBehind(ctx)
			etag := settled(ctx, b, "put")
			Expect(b.put(ctx, b.s, "put", "~~", op.PutParams{IfMatch: "another"})).To(MatchError(op.ErrPreconditionFailed))
			Expect(b.put(ctx, b.s, "put", "~~", op.PutParams{IfMatch: etag})).To(Succeed())
			Expect(b.current(ctx, "put")).To(HaveEach("~~"))

			etag = settled(ctx, b, "deleted")
			_, err := b.s.DeleteObject(ctx, b.rec, meta.ObjKey{Name: "deleted"}, op.DeleteParams{MarkerOwner: b.owner, IfMatch: etag})
			Expect(err).NotTo(HaveOccurred())
			Expect(b.current(ctx, "deleted")).To(HaveEach("404"))
		})

		It("gives way to every write linked after it, whichever of its requests that lands before", func(ctx SpecContext) {
			b := newBehind(ctx)
			var wrong []string
			gaveWay := 0
			for what, act := range map[string]func(ctx context.Context, name string) (string, error){
				"radosgw": b.radosgwPut,
				"rgw-go":  func(ctx context.Context, name string) (string, error) { return b.writeOn(ctx, b.other, name, "~~~") },
			} {
				for k := 0; ; k++ {
					name := fmt.Sprintf("%s at %d", what, k)
					etag := settled(ctx, b, name)
					log := b.tap.Record(cephtap.Writes, cephtap.Calls("bucket_link_olh"))
					var other string
					var oerr error
					after := false
					at := b.tap.On(b.toBucket).Skip(k).MayTakeNone().Before(func(ctx context.Context, o cephtap.Op) {
						links := len(log.Ops())
						after = links > 1 || links == 1 && !cephtap.Calls("bucket_link_olh")(o)
						other, oerr = act(ctx, name)
					}).Send()
					err := b.put(ctx, b.s, name, "~~", op.PutParams{IfMatch: etag})
					at.Disarm()
					Expect(oerr).NotTo(HaveOccurred(), name)
					if at.Hits() == 0 {
						Expect(err).NotTo(HaveOccurred())
						break
					}
					if !after {
						continue // the condition may have seen it
					}
					gaveWay++
					if !errors.Is(err, op.ErrPreconditionFailed) { // as after a write linked before it
						Expect(err).NotTo(HaveOccurred(), name)
					}
					if got := b.current(ctx, name); got[0] != other || got[1] != other {
						wrong = append(wrong, fmt.Sprintf("%s: reads as %s, not %s", name, strings.Join(got, " and "), other))
					}
				}
			}
			Expect(gaveWay).To(BeNumerically(">", 10))
			Expect(wrong).To(BeEmpty())
		})

		It("gives way to a write linked after it, which its condition was not checked on", func(ctx SpecContext) {
			b := newBehind(ctx)
			etag := settled(ctx, b, "k")
			var after string
			b.tap.On(cephtap.Writes, cephtap.Calls("bucket_link_olh")).Skip(1).Before(func(ctx context.Context, _ cephtap.Op) {
				defer GinkgoRecover()
				var err error
				after, err = b.radosgwPut(ctx, "k")
				Expect(err).NotTo(HaveOccurred())
			}).Send()
			Expect(b.put(ctx, b.s, "k", "~~", op.PutParams{IfMatch: etag})).To(Succeed())
			Expect(b.current(ctx, "k")).To(HaveEach(after))
		})
	})

	It("reads as written when it completes an upload", func(ctx SpecContext) {
		b := newBehind(ctx)
		b.behindHead(ctx, "k", deep)
		_, complete := b.upload(ctx, "k")
		Expect(complete("~~")).To(Succeed())
		Expect(b.current(ctx, "k")).To(HaveEach("~~"))
	})

	It("reads as written once the retry of a completion that stopped anywhere succeeds", func(ctx SpecContext) {
		b := newBehind(ctx)
		var wrong []string
		retried := 0
		for _, dies := range []bool{false, true} {
			for k := 0; ; k++ {
				name := fmt.Sprintf("dies %t at %d", dies, k)
				b.behindHead(ctx, name, deep)
				Expect(b.s.DropOLHPendingForTest(ctx, b.rec, meta.ObjKey{Name: name})).To(Succeed())
				_, complete := b.upload(ctx, name)
				links := b.tap.Record(cephtap.Writes, cephtap.Calls("bucket_link_olh"))
				at := b.tap.On(b.toBucket).Skip(k).MayTakeNone()
				if dies {
					at = at.Every().MayTakeNone()
				}
				stop := at.Refuse(cephtap.EIO)
				err := complete("~~")
				stop.Disarm()
				if stop.Hits() == 0 {
					Expect(err).NotTo(HaveOccurred())
					break
				}
				if err == nil || len(links.Ops()) == 0 {
					continue
				}
				if err = complete("~~~"); err != nil {
					continue // nothing is acknowledged
				}
				retried++
				// The retry stores a version of its own where the first left none.
				if got := b.current(ctx, name); got[0] != got[1] || got[0] != "~~" && got[0] != "~~~" {
					wrong = append(wrong, name+": reads as "+strings.Join(got, " and "))
				}
			}
		}
		Expect(retried).To(BeNumerically(">", 5))
		Expect(wrong).To(BeEmpty())
	})

	// A completion that stopped before its replay, whose key others then changed.
	for _, recorded := range []bool{true, false} {
		Context(fmt.Sprintf("a completion's retry, the completion recorded: %t", recorded), func() {
			var (
				b     *behind
				retry func(ctx context.Context) error
			)
			BeforeEach(func(ctx SpecContext) { b = newBehind(ctx) })

			expire := func(ctx context.Context) {
				GinkgoHelper()
				Expect(b.s.DropOLHPendingForTest(ctx, b.rec, meta.ObjKey{Name: "k"})).To(Succeed())
			}
			unrecord := func(ctx context.Context, id string) {
				GinkgoHelper()
				w := radosclient.NewWriteOp()
				w.RmXattr(meta.AttrPrefix + "mp_completion_tag")
				b.edit(ctx, b.extra, metaOID(b.rec, "k", id), w)
			}
			stopped := func(ctx context.Context) {
				GinkgoHelper()
				id, complete := b.upload(ctx, "k")
				stop := b.tap.On(cephtap.Reads, cephtap.Calls("bucket_read_olh_log")).Every().Refuse(cephtap.EIO)
				Expect(complete("~~")).NotTo(Succeed())
				stop.Disarm()
				expire(ctx)
				if !recorded {
					unrecord(ctx, id)
				}
				retry = func(context.Context) error { return complete("~~~") }
			}
			radosgwDelete := func(ctx context.Context, instance string) {
				GinkgoHelper()
				_, err := b.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(behindBucket), Key: aws.String("k"), VersionId: aws.String(instance)})
				Expect(err).NotTo(HaveOccurred())
			}
			It("shows its version where the completion's replay is still to come", func(ctx SpecContext) {
				b.behindHead(ctx, "k", deep)
				expire(ctx)
				id, complete := b.upload(ctx, "k")
				b.tap.On(cephtap.Writes, cephtap.Calls("bucket_link_olh")).Skip(1).Refuse(cephtap.EIO)
				Expect(complete("~~")).NotTo(Succeed())
				if !recorded {
					unrecord(ctx, id)
				}
				Expect(complete("~~~")).To(Succeed())
				Expect(b.current(ctx, "k")).To(HaveEach("~~"))
			})

			// unchanged has the retry succeed, link nothing and leave the key
			// reading as want.
			unchanged := func(ctx context.Context, want string) {
				GinkgoHelper()
				expire(ctx)
				Expect(b.current(ctx, "k")).To(HaveEach(want), "before the retry")
				links := b.tap.Record(cephtap.Writes, cephtap.Calls("bucket_link_olh"))
				Expect(retry(ctx)).To(Succeed())
				Expect(b.current(ctx, "k")).To(HaveEach(want), "after the retry")
				Expect(links.Ops()).To(BeEmpty())
			}

			It("does not show an older version that a delete by id made current", func(ctx SpecContext) {
				b.behindHead(ctx, "k", deep)
				expire(ctx)
				stopped(ctx)
				id, err := b.radosgwPut(ctx, "k")
				Expect(err).NotTo(HaveOccurred())
				radosgwDelete(ctx, id)
				unchanged(ctx, "+5")
			})

			It("does not replay a delete by id that found the entry lost", func(ctx SpecContext) {
				for _, v := range []string{"+0", "+1", "+2"} {
					b.write(ctx, "k", v)
				}
				stopped(ctx)
				Expect(b.write(ctx, "k", "+b")).To(Equal("+b"))
				Expect(b.s.ClearOLHIndexForTest(ctx, b.rec, meta.ObjKey{Name: "k"})).To(Succeed())
				radosgwDelete(ctx, "+0")
				unchanged(ctx, "+b")
			})

			It("does not go above a later write when a delete by id made its version current", func(ctx SpecContext) {
				stopped(ctx)
				Expect(b.write(ctx, "k", "+b")).To(Equal("+b"))
				Expect(b.s.ClearOLHIndexForTest(ctx, b.rec, meta.ObjKey{Name: "k"})).To(Succeed())
				id, err := b.radosgwPut(ctx, "k")
				Expect(err).NotTo(HaveOccurred())
				radosgwDelete(ctx, id)
				e, err := b.s.OLHEntryForTest(ctx, b.rec, meta.ObjKey{Name: "k"})
				Expect(err).NotTo(HaveOccurred())
				Expect(e.Key.Instance).To(Equal("~~"), "the class names the completion's version")
				unchanged(ctx, "+b")
			})

			It("does not take a delete's link of its version for its own", func(ctx SpecContext) {
				stopped(ctx)
				Expect(b.write(ctx, "k", "+b")).To(Equal("+b"))
				Expect(b.s.ClearOLHIndexForTest(ctx, b.rec, meta.ObjKey{Name: "k"})).To(Succeed())
				id, err := b.radosgwPut(ctx, "k")
				Expect(err).NotTo(HaveOccurred())
				stop := b.beside.On(cephtap.Reads, cephtap.Calls("bucket_read_olh_log")).Every().Refuse(cephtap.EIO)
				_, err = b.other.DeleteObject(ctx, b.rec, meta.ObjKey{Name: "k", Instance: id}, op.DeleteParams{})
				Expect(err).To(HaveOccurred())
				stop.Disarm()
				settle(b.other)
				e, err := b.s.OLHEntryForTest(ctx, b.rec, meta.ObjKey{Name: "k"})
				Expect(err).NotTo(HaveOccurred())
				Expect(e.Key.Instance).To(Equal("~~"), "the class names the completion's version")
				var linked []string
				for _, entries := range e.PendingLog {
					for _, l := range entries {
						if l.Op == rgw.OLHOpLinkOLH {
							linked = append(linked, l.Key.Instance)
						}
					}
				}
				Expect(linked).To(ContainElement("~~"), "the delete's link is still in the log")
				unchanged(ctx, "+b")
			})

			It("does not show an older version that a delete by id made current while its link is still in the log", func(ctx SpecContext) {
				b.behindHead(ctx, "k", deep)
				expire(ctx)
				stopped(ctx)
				stop := b.beside.On(cephtap.Reads, cephtap.Calls("bucket_read_olh_log")).Every().Refuse(cephtap.EIO)
				Expect(b.put(ctx, b.other, "k", "+b", op.PutParams{})).NotTo(Succeed())
				_, err := b.other.DeleteObject(ctx, b.rec, meta.ObjKey{Name: "k", Instance: "+b"}, op.DeleteParams{})
				Expect(err).To(HaveOccurred())
				stop.Disarm()
				settle(b.other)
				e, err := b.s.OLHEntryForTest(ctx, b.rec, meta.ObjKey{Name: "k"})
				Expect(err).NotTo(HaveOccurred())
				Expect(e.Key.Instance).To(HavePrefix("+"), "the class names an older version")
				unchanged(ctx, "+5")
			})

			It("leaves the key as it reads once a later write's replay has taken its link", func(ctx SpecContext) {
				b.behindHead(ctx, "k", deep)
				expire(ctx)
				stopped(ctx)
				_, err := b.radosgwPut(ctx, "k")
				Expect(err).NotTo(HaveOccurred())
				unchanged(ctx, "+5")
			})
		})
	}

	It("shows no older version when a write and its delete by id land before a read of a completion's retry", func(ctx SpecContext) {
		b := newBehind(ctx)
		var got []string
		for k := 0; ; k++ {
			name := fmt.Sprintf("k%d", k)
			b.behindHead(ctx, name, deep)
			Expect(b.s.DropOLHPendingForTest(ctx, b.rec, meta.ObjKey{Name: name})).To(Succeed())
			_, complete := b.upload(ctx, name)
			b.tap.On(cephtap.Writes, cephtap.Calls("bucket_link_olh")).Skip(1).Refuse(cephtap.EIO)
			Expect(complete("~~")).NotTo(Succeed())
			Expect(b.s.DropOLHPendingForTest(ctx, b.rec, meta.ObjKey{Name: name})).To(Succeed())
			arm := b.tap.On(cephtap.Reads, b.toBucket).Skip(k).MayTakeNone().Before(func(ctx context.Context, _ cephtap.Op) {
				defer GinkgoRecover()
				id, err := b.radosgwPut(ctx, name)
				Expect(err).NotTo(HaveOccurred())
				_, err = b.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(behindBucket), Key: aws.String(name), VersionId: aws.String(id)})
				Expect(err).NotTo(HaveOccurred())
			}).Send()
			Expect(complete("~~~")).To(Succeed())
			arm.Disarm()
			if arm.Hits() == 0 {
				break
			}
			// Else the first read replays the delete itself.
			Expect(b.s.DropOLHPendingForTest(ctx, b.rec, meta.ObjKey{Name: name})).To(Succeed())
			got = append(got, b.current(ctx, name)...)
		}
		Expect(len(got)).To(BeNumerically(">", 6))
		Expect(got).To(HaveEach(BeElementOf("~~", "+5")))
	})

	It("fails a completion's retry that cannot read the entry, and shows it on the next", func(ctx SpecContext) {
		b := newBehind(ctx)
		refused := 0
		for k := 2; ; k++ { // the first two read the version's own entries
			name := fmt.Sprintf("k%d", k)
			b.behindHead(ctx, name, deep)
			Expect(b.s.DropOLHPendingForTest(ctx, b.rec, meta.ObjKey{Name: name})).To(Succeed())
			_, complete := b.upload(ctx, name)
			b.tap.On(cephtap.Writes, cephtap.Calls("bucket_link_olh")).Skip(1).Refuse(cephtap.EIO)
			Expect(complete("~~")).NotTo(Succeed())
			Expect(b.s.DropOLHPendingForTest(ctx, b.rec, meta.ObjKey{Name: name})).To(Succeed())
			read := b.tap.On(cephtap.Reads, cephtap.Calls("bi_get")).Skip(k).MayTakeNone().Refuse(cephtap.EIO)
			err := complete("~~~")
			read.Disarm()
			if read.Hits() == 0 {
				Expect(err).NotTo(HaveOccurred())
				break
			}
			refused++
			Expect(err).To(MatchError(op.ErrInternalError), "bi_get %d refused", k)
			Expect(complete("~~~")).To(Succeed())
			Expect(b.current(ctx, name)).To(HaveEach("~~"))
		}
		Expect(refused).To(BeNumerically(">=", 2), "the first look and the one before the link")
	})

	It("shows a completion that its retry linked and stopped", func(ctx SpecContext) {
		b := newBehind(ctx)
		b.behindHead(ctx, "k", deep)
		Expect(b.s.DropOLHPendingForTest(ctx, b.rec, meta.ObjKey{Name: "k"})).To(Succeed())
		_, complete := b.upload(ctx, "k")
		// Refused with ETIMEDOUT, the link may have landed: the version stays.
		b.tap.On(cephtap.Writes, cephtap.Calls("bucket_link_olh")).Refuse(cephtap.ETIMEDOUT)
		Expect(complete("~~")).NotTo(Succeed())
		listed := func() []string {
			var ids []string
			for _, v := range b.versions(ctx, "k") {
				ids = append(ids, v.Key.Instance)
			}
			return ids
		}
		Expect(listed()).NotTo(ContainElement("~~"))
		stop := b.tap.On(cephtap.Reads, cephtap.Calls("bucket_read_olh_log")).Every().Refuse(cephtap.EIO)
		Expect(complete("~~~")).NotTo(Succeed())
		stop.Disarm()
		Expect(listed()).To(ContainElement("~~"))
		Expect(b.s.DropOLHPendingForTest(ctx, b.rec, meta.ObjKey{Name: "k"})).To(Succeed())
		Expect(complete("~~~")).To(Succeed())
		Expect(b.current(ctx, "k")).To(HaveEach("~~"))
	})

	It("shows a completion whose retry stopped after its second link", func(ctx SpecContext) {
		b := newBehind(ctx)
		b.behindHead(ctx, "k", deep)
		Expect(b.s.DropOLHPendingForTest(ctx, b.rec, meta.ObjKey{Name: "k"})).To(Succeed())
		_, complete := b.upload(ctx, "k")
		b.tap.On(cephtap.Writes, cephtap.Calls("bucket_link_olh")).Skip(1).Refuse(cephtap.EIO)
		Expect(complete("~~")).NotTo(Succeed())
		Expect(b.s.DropOLHPendingForTest(ctx, b.rec, meta.ObjKey{Name: "k"})).To(Succeed())
		b.tap.On(cephtap.Reads, cephtap.Calls("bucket_read_olh_log")).Refuse(cephtap.EIO)
		Expect(complete("~~")).NotTo(Succeed())
		Expect(complete("~~")).To(Succeed())
		Expect(b.current(ctx, "k")).To(HaveEach("~~"))
	})

	It("fails when the index no longer holds the version its entry names", func(ctx SpecContext) {
		b := newBehind(ctx)
		b.behindHead(ctx, "k", deep)
		Expect(b.s.DropOLHPendingForTest(ctx, b.rec, meta.ObjKey{Name: "k"})).To(Succeed())
		st, err := b.other.StatObject(ctx, b.rec, meta.ObjKey{Name: "k"})
		Expect(err).NotTo(HaveOccurred())
		b.tap.On(cephtap.Reads, cephtap.Calls("bi_get")).Before(func(ctx context.Context, _ cephtap.Op) {
			defer GinkgoRecover()
			gen := b.rec.Info.Layout.Current
			for i := range max(gen.Layout.Normal.NumShards, 1) {
				w := radosclient.NewWriteOp()
				w.OmapRmKeys([]string{rgw.InstanceIndexKey(rgw.ObjKey{Name: "k", Instance: "~~"}, false)})
				b.edit(ctx, b.index, b.rec.Info.IndexShardOID(gen, i), w)
			}
		}).Send()
		Expect(b.put(ctx, b.s, "k", "~~", op.PutParams{IfMatch: string(st.Attrs[meta.AttrETag])})).NotTo(Succeed())
	})

	It("links nothing for a delete by its id that has the class name a delete marker", func(ctx SpecContext) {
		b := newBehind(ctx)
		// The class names the version listed next below the deleted one. The
		// radosgw's take the epochs from 2 on, so its third is listed above the
		// marker of epoch 3 once its second is gone, at whose epoch it may be
		// listed first.
		b.behindHead(ctx, "k", loss{versions: []string{"+0", "", "+1", "+2", "+3", "+4", "+5"}})
		second, err := b.radosgwPut(ctx, "k")
		Expect(err).NotTo(HaveOccurred())
		third, err := b.radosgwPut(ctx, "k")
		Expect(err).NotTo(HaveOccurred())
		_, err = b.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(behindBucket), Key: aws.String("k"), VersionId: aws.String(second)})
		Expect(err).NotTo(HaveOccurred())
		Expect(b.s.DropOLHPendingForTest(ctx, b.rec, meta.ObjKey{Name: "k"})).To(Succeed())
		links := b.tap.Record(cephtap.Writes, cephtap.Calls("bucket_link_olh"))
		_, err = b.s.DeleteObject(ctx, b.rec, meta.ObjKey{Name: "k", Instance: third}, op.DeleteParams{})
		Expect(err).NotTo(HaveOccurred())
		Expect(links.Ops()).To(BeEmpty())
		e, err := b.s.OLHEntryForTest(ctx, b.rec, meta.ObjKey{Name: "k"})
		Expect(err).NotTo(HaveOccurred())
		Expect(e.DeleteMarker).To(BeTrue(), "the class names the marker")
	})

	It("links a version that is only listed again once", func(ctx SpecContext) {
		b := newBehind(ctx)
		b.behindHead(ctx, "k", deep)
		head, err := b.s.ReadOLHHeadForTest(ctx, b.rec, meta.ObjKey{Name: "k"})
		Expect(err).NotTo(HaveOccurred())
		links := b.tap.Record(cephtap.Writes, cephtap.Calls("bucket_link_olh"))
		Expect(b.s.SetOLHForTest(ctx, b.rec, meta.ObjKey{Name: "k", Instance: "+0"}, driver.OLHLink{Relink: driver.OLHRelinkForTest(head)})).To(Succeed())
		Expect(links.Ops()).To(HaveLen(1))
	})
})

var _ = Describe("a write to a versioned key whose OLH entry is whole", cephtest.CheckCluster, func() {
	It("sends no request more", func(ctx SpecContext) {
		b := newBehind(ctx)
		b.write(ctx, "k", "+0")
		link := []string{"write", "write bucket_link_olh", "read bucket_read_olh_log", "write", "write bucket_trim_olh_log"}
		put := append([]string{"write bucket_prepare_op", "write obj_store_pg_ver", "write bucket_complete_op", "read read"}, link...)
		Expect(b.sent(func() { b.write(ctx, "k", "~~") })).To(Equal(put))
		Expect(b.sent(func() { b.write(ctx, "k", "") })).To(Equal(append([]string{"read read"}, link...)))
	})

	It("sends one request more to delete a version, the read of the lock it may carry", func(ctx SpecContext) {
		b := newBehind(ctx)
		b.write(ctx, "k", "+0")
		b.write(ctx, "k", "+1")
		sent := b.sent(func() {
			_, err := b.s.DeleteObject(ctx, b.rec, meta.ObjKey{Name: "k", Instance: "+0"}, op.DeleteParams{})
			Expect(err).NotTo(HaveOccurred())
			settle(b.s)
		})
		Expect(sent).To(Equal([]string{
			"read bi_get", "read read", "read read", "write", "write bucket_unlink_instance", "read bucket_read_olh_log",
			"read read", "read bi_get", "write bucket_prepare_op", "write obj_remove", "write bucket_complete_op", "write", "write bucket_trim_olh_log",
		}))
	})

	It("looks once at the entry and once at the head when another replay has taken its link", func(ctx SpecContext) {
		b := newBehind(ctx)
		b.write(ctx, "k", "+0")
		b.tap.On(cephtap.Reads, cephtap.Calls("bucket_read_olh_log")).Before(func(ctx context.Context, _ cephtap.Op) { b.radosgwReads(ctx, "k") }).Send()
		sent := b.sent(func() { b.write(ctx, "k", "~~") })
		Expect(sent[len(sent)-4:]).To(Equal([]string{"read bucket_read_olh_log", "write", "read bi_get", "read read"}))
		Expect(b.current(ctx, "k")).To(HaveEach("~~"))
	})

	It("links nothing again below a later write whose replay is still to come", func(ctx SpecContext) {
		b := newBehind(ctx)
		b.write(ctx, "k", "+0")
		b.tap.On(cephtap.Reads, cephtap.Calls("bucket_read_olh_log")).Before(func(ctx context.Context, _ cephtap.Op) {
			b.radosgwReads(ctx, "k")
		}).Send()
		b.tap.On(cephtap.Reads, cephtap.Calls("bi_get")).Before(func(ctx context.Context, _ cephtap.Op) {
			defer GinkgoRecover()
			b.other.StopAfterOLHLinkForTest(true)
			defer b.other.StopAfterOLHLinkForTest(false)
			Expect(b.put(ctx, b.other, "k", "~~~", op.PutParams{})).To(Succeed())
		}).Send()
		log := b.tap.Record(cephtap.Writes, cephtap.Calls("bucket_link_olh"))
		b.write(ctx, "k", "~~")
		Expect(log.Ops()).To(HaveLen(1))
		Expect(b.rgwGoReads(ctx, "k")).To(Equal("~~~"))
	})
})
