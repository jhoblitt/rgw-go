//go:build integration

package driver_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/objectlock"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
)

// withArgs is a site whose gateways take more options.
type withArgs struct {
	rgwpause.Site
	more []string
}

func (w withArgs) Args() []string { return slices.Concat(w.Site.Args(), w.more) }

// restart starts a radosgw with more options in place of b's, which it kills.
func (b *behind) restart(ctx context.Context, more ...string) {
	GinkgoHelper()
	b.gw.Kill()
	b.gw = rgwpause.Start(ctx, withArgs{b.site, more})
	b.client = cephtest.S3Client(b.gw.URL, "ALICE", "secret")
}

// radosgwDies has radosgw PUT name and end between its link and its replay, and
// starts another.
func (b *behind) radosgwDies(ctx context.Context, name string) {
	GinkgoHelper()
	b.radosgwDiesAt(ctx, name, "exec rgw.bucket_read_olh_log")
}

// radosgwDiesAt has radosgw PUT name and end before its index request with step,
// and starts another.
func (b *behind) radosgwDiesAt(ctx context.Context, name, step string) {
	GinkgoHelper()
	h := b.gw.Hold(rgwpause.At{Pool: b.index, Step: step})
	done := make(chan error, 1)
	dying, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		_, err := b.radosgwPut(dying, name)
		done <- err
	}()
	Expect(h.Reached(ctx)).Error().NotTo(HaveOccurred())
	b.gw.Kill()
	cancel()
	Eventually(done).WithContext(ctx).Should(Receive(HaveOccurred()))
	b.gw = rgwpause.Start(ctx, b.site)
	b.client = cephtest.S3Client(b.gw.URL, "ALICE", "secret")
}

func (b *behind) radosgwDelete(ctx context.Context, name, id string) error {
	in := &s3.DeleteObjectInput{Bucket: aws.String(behindBucket), Key: aws.String(name)}
	if id != "" {
		in.VersionId = aws.String(id)
	}
	_, err := b.client.DeleteObject(ctx, in)
	return err
}

// versioning has radosgw set the bucket's versioning.
func (b *behind) versioning(ctx context.Context, status types.BucketVersioningStatus) {
	GinkgoHelper()
	_, err := b.client.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{
		Bucket: aws.String(behindBucket), VersioningConfiguration: &types.VersioningConfiguration{Status: status},
	})
	Expect(err).NotTo(HaveOccurred())
}

// expire takes the pending attrs off name's head, as rgw_olh_pending_timeout_sec
// lets the next read do.
func (b *behind) expire(ctx context.Context, name string) {
	GinkgoHelper()
	Expect(b.other.DropOLHPendingForTest(ctx, b.rec, meta.ObjKey{Name: name})).To(Succeed())
}

// removeHead takes name's OLH head away.
func (b *behind) removeHead(ctx context.Context, name string) {
	GinkgoHelper()
	w := radosclient.NewWriteOp()
	w.Remove()
	b.edit(ctx, b.data, b.rec.Info.Bucket.Marker+"_"+name, w)
}

func (b *behind) head(ctx context.Context, name string) *op.ObjectState {
	GinkgoHelper()
	h, err := b.other.ReadOLHHeadForTest(ctx, b.rec, meta.ObjKey{Name: name})
	Expect(err).NotTo(HaveOccurred())
	return h
}

// entry is name's OLH entry, its zero value for none.
func (b *behind) entry(ctx context.Context, name string) rgw.OLHEntry {
	GinkgoHelper()
	e, err := b.other.OLHEntryForTest(ctx, b.rec, meta.ObjKey{Name: name})
	if err != nil {
		Expect(err).To(MatchError(radosclient.ErrNotFound))
	}
	return e
}

// putDies is a PUT of a version by an rgw-go that ends before its replay.
func (b *behind) putDies(ctx context.Context, name, instance string) {
	GinkgoHelper()
	b.other.StopAfterOLHLinkForTest(true)
	defer b.other.StopAfterOLHLinkForTest(false)
	Expect(b.put(ctx, b.other, name, instance, op.PutParams{})).To(Succeed())
}

// gone are the ways to a key whose OLH head is gone while its OLH entry stands.
// Each returns the version the entry names.
var gone = map[string]func(b *behind, ctx context.Context, name string) string{
	// The gateway of the key's first PUT ends before its replay, the pending attr
	// expires, and a radosgw's cancel removes the head, whose removal it is.
	"its first writer died": func(b *behind, ctx context.Context, name string) string {
		b.putDies(ctx, name, "m")
		b.expire(ctx, name)
		b.removeHead(ctx, name)
		return "m"
	},
	// The entry of such a PUT is lost and its version deleted by a radosgw, which
	// leaves the version's list entry, and the next PUT ends the same way.
	"its entry was lost before that": func(b *behind, ctx context.Context, name string) string {
		b.putDies(ctx, name, "+0")
		Expect(b.other.ClearOLHIndexForTest(ctx, b.rec, meta.ObjKey{Name: name})).To(Succeed())
		Expect(b.radosgwDelete(ctx, name, "+0")).To(Succeed())
		b.expire(ctx, name)
		b.putDies(ctx, name, "m")
		b.expire(ctx, name)
		Expect(b.radosgwDelete(ctx, name, "m")).To(Succeed())
		return "m"
	},
}

// headGone checks that name is as gone's ways leave it.
func (b *behind) headGone(ctx context.Context, name, instance string) {
	GinkgoHelper()
	Expect(b.head(ctx, name).Exists).To(BeFalse(), name)
	e := b.entry(ctx, name)
	Expect([]any{e.Key.Instance, e.Exists, e.PendingRemoval}).To(Equal([]any{instance, true, false}), name)
}

// wrong says how name is not as a key whose current version is want, "404" for a
// delete marker or no version: both gateways read it, its OLH head and entry
// agree on it, and with quiet nothing is left pending on the head.
func (b *behind) wrong(ctx context.Context, name string, quiet bool, want ...string) string {
	GinkgoHelper()
	h, e := b.head(ctx, name), b.entry(ctx, name)
	pending := 0
	for attr := range h.Attrs {
		if strings.HasPrefix(attr, meta.AttrOLHPendingPrefix) {
			pending++
		}
	}
	got := b.current(ctx, name)
	named := e.Key.Instance
	if e.DeleteMarker || named == "" {
		named = "404"
	}
	if got[0] == got[1] && slices.Contains(want, got[0]) && named == got[0] &&
		e.Tag == string(h.Attrs[meta.AttrOLHIDTag]) && (!quiet || pending == 0) {
		return ""
	}
	return fmt.Sprintf("%s: want %q, reads %v, entry names %s (head tag %s, entry tag %s), %d pending", name, want, got, named, h.Attrs[meta.AttrOLHIDTag], e.Tag, pending)
}

var _ = Describe("a key whose OLH head is gone while its OLH entry stands", cephtest.CheckCluster, func() {
	It("is what radosgws alone leave, and takes no PUT of theirs until rgw-go writes it", func(ctx SpecContext) {
		b := newBehind(ctx)
		b.radosgwDies(ctx, "k")
		first := b.entry(ctx, "k").Key.Instance
		b.restart(ctx, "--rgw-olh-pending-timeout-sec=1", "--rgw-debug-inject-set-olh-err=5")
		time.Sleep(2 * time.Second)
		Expect(b.radosgwReads(ctx, "k")).To(Equal("404"))
		Expect(b.radosgwPut(ctx, "k")).Error().To(HaveOccurred())
		b.restart(ctx)
		b.headGone(ctx, "k", first)
		for range 2 {
			_, err := b.radosgwPut(ctx, "k")
			Expect(err).To(MatchError(ContainSubstring("NoSuchKey")))
		}
		Expect(b.put(ctx, b.s, "k", "~~", op.PutParams{})).To(Succeed())
		Expect(b.wrong(ctx, "k", true, "~~")).To(BeEmpty())
		id, err := b.radosgwPut(ctx, "k")
		Expect(err).NotTo(HaveOccurred())
		Expect(b.wrong(ctx, "k", true, id)).To(BeEmpty())
		var listed []string
		for _, v := range b.versions(ctx, "k") {
			listed = append(listed, v.Key.Instance)
		}
		Expect(listed).To(ContainElements(first, "~~", id))
	})

	It("reads as written", func(ctx SpecContext) {
		b := newBehind(ctx)
		kinds := map[string]func(name string) (string, error){
			"PUT sorting first": func(name string) (string, error) { return b.writeOn(ctx, b.s, name, "!") },
			"PUT sorting last":  func(name string) (string, error) { return b.writeOn(ctx, b.s, name, "~~") },
			"delete marker":     func(name string) (string, error) { return b.writeOn(ctx, b.s, name, "") },
			"completion": func(name string) (string, error) {
				_, complete := b.upload(ctx, name)
				return "~~", complete("~~")
			},
			"null PUT": func(name string) (string, error) {
				susp := *b.rec
				susp.Info.Flags |= meta.BucketVersionsSuspended
				_, err := b.s.PutObject(ctx, &susp, meta.ObjKey{Name: name}, strings.NewReader("null"), op.PutParams{Attrs: b.attrs(), Size: 4})
				settle(b.s)
				return "", err
			},
		}
		var wrong []string
		for way, leave := range gone {
			for kind, write := range kinds {
				name := way + ", " + kind
				b.headGone(ctx, name, leave(b, ctx, name))
				want, err := write(name)
				Expect(err).NotTo(HaveOccurred(), name)
				if kind == "null PUT" {
					Expect(b.rgwGoReads(ctx, name)).To(BeEmpty(), name)
					Expect(b.radosgwReads(ctx, name)).To(Or(BeEmpty(), Equal("null")), name)
				} else if w := b.wrong(ctx, name, true, want); w != "" {
					wrong = append(wrong, w)
				}
				id, err := b.radosgwPut(ctx, name)
				Expect(err).NotTo(HaveOccurred(), name)
				if w := b.wrong(ctx, name, true, id); w != "" {
					wrong = append(wrong, "then radosgw's "+w)
				}
			}
		}
		Expect(wrong).To(BeEmpty())
	})

	It("reads as written, or as a request beside it, whatever lands before each of its requests", func(ctx SpecContext) {
		b := newBehind(ctx)
		beside := map[string]func(ctx context.Context, name string) (string, error){
			"rgw-go's PUT":    func(ctx context.Context, name string) (string, error) { return b.writeOn(ctx, b.other, name, "~~~") },
			"rgw-go's marker": func(ctx context.Context, name string) (string, error) { return b.writeOn(ctx, b.other, name, "") },
			"rgw-go's failed PUT": func(ctx context.Context, name string) (string, error) {
				at := b.beside.On(cephtap.Calls("bucket_link_olh")).Refuse(cephtap.EIO)
				err := b.put(ctx, b.other, name, "~~~", op.PutParams{})
				at.Disarm()
				if err == nil {
					return "", fmt.Errorf("the refused PUT of %s succeeded", name)
				}
				return "", nil
			},
			"radosgw's PUT": func(ctx context.Context, name string) (string, error) {
				id, _ := b.radosgwPut(ctx, name) //nolint:errcheck // refused while the head is gone
				return id, nil
			},
			"radosgw's marker": func(ctx context.Context, name string) (string, error) { return "404", b.radosgwDelete(ctx, name, "") },
			"a GET by each":    func(ctx context.Context, name string) (string, error) { b.current(ctx, name); return "", nil },
		}
		var wrong []string
		steps := 0
		for what, act := range beside {
			for _, instance := range []string{"~~", ""} {
				for k := 0; ; k++ {
					name := fmt.Sprintf("%s at %d, %q", what, k, instance)
					gone["its first writer died"](b, ctx, name)
					var other string
					var oerr error
					at := b.tap.On(b.toBucket).Skip(k).MayTakeNone().Before(func(ctx context.Context, _ cephtap.Op) { other, oerr = act(ctx, name) }).Send()
					want := b.write(ctx, name, instance)
					at.Disarm()
					Expect(oerr).NotTo(HaveOccurred(), name)
					wants := []string{want}
					if other != "" {
						wants = append(wants, other)
					}
					// A radosgw that meets the repair leaves its own mark to expire.
					if w := b.wrong(ctx, name, !strings.HasPrefix(what, "radosgw"), wants...); w != "" {
						wrong = append(wrong, w)
					}
					if at.Hits() == 0 {
						steps = max(steps, k)
						break
					}
				}
			}
		}
		Expect(steps).To(BeNumerically(">", 10))
		Expect(wrong).To(BeEmpty())
	})

	It("reads as written beside a radosgw stopped before each of its requests", func(ctx SpecContext) {
		b := newBehind(ctx)
		acts := map[string]func(ctx context.Context, name string) (string, error){
			"PUT":          b.radosgwPut,
			"marker":       func(ctx context.Context, name string) (string, error) { return "404", b.radosgwDelete(ctx, name, "") },
			"DELETE by id": func(ctx context.Context, name string) (string, error) { return "", b.radosgwDelete(ctx, name, "m") },
			"GET":          func(ctx context.Context, name string) (string, error) { b.radosgwReads(ctx, name); return "", nil },
		}
		type result struct {
			reads string
			err   error
		}
		var wrong []string
		for what, act := range acts {
			for _, instance := range []string{"~~", ""} {
				first := fmt.Sprintf("radosgw's %s alone, %q", what, instance)
				gone["its first writer died"](b, ctx, first)
				from := len(b.gw.Calls())
				_, _ = act(ctx, first) //nolint:errcheck // a PUT is refused
				calls := slices.DeleteFunc(b.gw.Calls()[from:], func(c rgwpause.Call) bool { return c.Pool != b.index && c.Pool != b.data })
				Expect(calls).NotTo(BeEmpty(), what)
				nth := map[meta.Pool]int{}
				for i, c := range calls {
					nth[c.Pool]++
					name := fmt.Sprintf("radosgw's %s before request %d, %s, %q", what, i, c, instance)
					gone["its first writer died"](b, ctx, name)
					h := b.gw.Hold(rgwpause.At{Pool: c.Pool, Nth: nth[c.Pool]})
					done := make(chan result, 1)
					go func() {
						reads, err := act(ctx, name)
						done <- result{reads, err}
					}()
					Expect(h.Reached(ctx)).Error().NotTo(HaveOccurred(), name)
					want := b.write(ctx, name, instance)
					if got := b.rgwGoReads(ctx, name); got != want {
						wrong = append(wrong, fmt.Sprintf("%s: while it is stopped %s reads as %s", name, want, got))
					}
					Expect(h.Release()).To(Succeed())
					var r result
					Eventually(done).WithContext(ctx).WithTimeout(30 * time.Second).Should(Receive(&r))
					wants := []string{want}
					if r.err == nil && r.reads != "" {
						wants = append(wants, r.reads)
					}
					if w := b.wrong(ctx, name, false, wants...); w != "" {
						wrong = append(wrong, w)
					}
				}
			}
		}
		Expect(wrong).To(BeEmpty())
	})

	It("is not what a write of rgw-go's leaves whose link or unlink fails", func(ctx SpecContext) {
		b := newBehind(ctx)
		fails := map[string]func(name string) error{
			"link": func(name string) error { return b.put(ctx, b.s, name, "~~", op.PutParams{}) },
			"marker": func(name string) error {
				_, err := b.writeOn(ctx, b.s, name, "")
				return err
			},
			"unlink": func(name string) error {
				_, err := b.s.DeleteObject(ctx, b.rec, meta.ObjKey{Name: name, Instance: "m"}, op.DeleteParams{})
				settle(b.s)
				return err
			},
		}
		for what, act := range fails {
			b.putDies(ctx, what, "m")
			b.expire(ctx, what)
			call := "bucket_link_olh"
			if what == "unlink" {
				call = "bucket_unlink_instance"
			}
			at := b.tap.On(cephtap.Writes, cephtap.Calls(call)).Refuse(cephtap.EIO)
			Expect(act(what)).NotTo(Succeed(), what)
			Expect(at.Hits()).To(Equal(1), what)
			Expect(b.head(ctx, what).Exists).To(BeTrue(), what)
			Expect(b.wrong(ctx, what, true, "m")).To(BeEmpty())
			id, err := b.radosgwPut(ctx, what)
			Expect(err).NotTo(HaveOccurred(), what)
			Expect(b.wrong(ctx, what, true, id)).To(BeEmpty())
		}
	})

	It("stays as it was, without a head, after a PUT whose link fails", func(ctx SpecContext) {
		b := newBehind(ctx)
		gone["its first writer died"](b, ctx, "k")
		at := b.tap.On(cephtap.Writes, cephtap.Calls("bucket_link_olh")).Refuse(cephtap.EIO)
		Expect(b.put(ctx, b.s, "k", "~~", op.PutParams{})).NotTo(Succeed())
		Expect(at.Hits()).To(Equal(1))
		b.headGone(ctx, "k", "m")
	})

	It("keeps a version whose head another request rewrote after a DELETE had judged it", func(ctx SpecContext) {
		b := newBehind(ctx)
		m := meta.ObjKey{Name: "k", Instance: "m"}
		gone["its first writer died"](b, ctx, "k")
		judged, err := b.s.StatObject(ctx, b.rec, m)
		Expect(err).NotTo(HaveOccurred())
		var tagged error
		at := b.tap.On(cephtap.Writes, cephtap.Calls("bucket_unlink_instance")).Before(func(ctx context.Context, _ cephtap.Op) {
			tagged = b.other.SetObjectAttrs(ctx, judged, map[string][]byte{"user.rgw.x-amz-meta-new": []byte("1")}, nil)
		}).Send()
		_, err = b.s.DeleteObject(ctx, b.rec, m, op.DeleteParams{Expect: judged})
		settle(b.s)
		Expect(at.Hits()).To(Equal(1))
		Expect(tagged).NotTo(HaveOccurred())
		Expect(err).To(MatchError(op.ErrConcurrentModification))
		st, err := b.other.StatObject(ctx, b.rec, m)
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Exists).To(BeTrue())
		Expect(b.versions(ctx, "k")).To(HaveLen(1))
		Expect(b.wrong(ctx, "k", true, "m")).To(BeEmpty())
	})

	It("answers a DELETE by the refusal its replay met before the head was lost, once the version is listed again", func(ctx SpecContext) {
		b := newBehind(ctx)
		stat := func(id string) *op.ObjectState {
			GinkgoHelper()
			st, err := b.other.StatObject(ctx, b.rec, meta.ObjKey{Name: "k", Instance: id})
			Expect(err).NotTo(HaveOccurred())
			Expect(st.Exists).To(BeTrue(), id)
			return st
		}
		hold := func(s *driver.Store, id, status string) {
			GinkgoHelper()
			Expect(s.SetObjectAttrs(ctx, stat(id), map[string][]byte{
				meta.AttrObjectLegalHold: objectlock.EncodeLegalHold(meta.ObjectLegalHold{Status: status}),
			}, nil)).To(Succeed())
		}
		remove := func(s *driver.Store, judged *op.ObjectState) error {
			_, err := s.DeleteObject(ctx, b.rec, judged.Key, op.DeleteParams{Expect: judged})
			settle(s)
			return err
		}
		b.write(ctx, "k", "l")
		b.write(ctx, "k", "m")

		unlink := []cephtap.Match{cephtap.Writes, cephtap.Calls("bucket_unlink_instance")}
		b.tap.On(unlink...).Before(func(context.Context, cephtap.Op) {
			defer GinkgoRecover()
			hold(b.other, "m", "ON")
		}).Send()
		// The replay has refused m's removal and is about to write the head, which
		// the DELETE's init wrote before.
		overtaken := b.tap.On(cephtap.Writes, cephtap.In(b.data), cephtap.Object(b.rec.Info.Bucket.Marker+"_k")).Skip(1).Before(func(context.Context, cephtap.Op) {
			defer GinkgoRecover()
			b.rgwGoReads(ctx, "k") // its replay keeps m for the hold and trims the log
			Expect(b.entry(ctx, "k").PendingLog).To(BeEmpty())
			hold(b.other, "m", "OFF")
			// A refused DELETE of l lists m again before l.
			b.beside.On(unlink...).Before(func(context.Context, cephtap.Op) {
				defer GinkgoRecover()
				hold(b.s, "l", "OFF")
			}).Send()
			Expect(remove(b.other, stat("l"))).To(MatchError(op.ErrConcurrentModification))
			Expect(b.versions(ctx, "k")).To(HaveLen(2))
			// The head is lost, and a radosgw makes another and dies before its link.
			b.removeHead(ctx, "k")
			b.radosgwDiesAt(ctx, "k", "exec rgw.bucket_link_olh")
			b.expire(ctx, "k")
		}).Send()
		Expect(remove(b.s, stat("m"))).To(MatchError(op.ErrConcurrentModification))
		Expect(overtaken.Hits()).To(Equal(1))
		stat("m")
		Expect(b.versions(ctx, "k")).To(HaveLen(2))
		Expect(b.wrong(ctx, "k", true, "m")).To(BeEmpty())
	})

	It("is not what a write leaves that can read neither the entry nor its link's answer", func(ctx SpecContext) {
		b := newBehind(ctx)
		b.putDies(ctx, "k", "m")
		b.expire(ctx, "k")
		link := b.tap.On(cephtap.Writes, cephtap.Calls("bucket_link_olh")).Refuse(cephtap.EIO)
		read := b.tap.On(cephtap.Reads, cephtap.Calls("bi_get")).Refuse(cephtap.EIO)
		Expect(b.put(ctx, b.s, "k", "~~", op.PutParams{})).NotTo(Succeed())
		Expect([]int{link.Hits(), read.Hits()}).To(Equal([]int{1, 1}))
		Expect(b.wrong(ctx, "k", true, "m")).To(BeEmpty())
	})

	It("is not what a write leaves that fails once a DELETE has taken the last version: no head stays", func(ctx SpecContext) {
		b := newBehind(ctx)
		b.putDies(ctx, "k", "m")
		var derr error
		b.tap.On(cephtap.Writes, cephtap.Calls("bucket_link_olh")).Before(func(ctx context.Context, _ cephtap.Op) {
			_, derr = b.other.DeleteObject(ctx, b.rec, meta.ObjKey{Name: "k", Instance: "m"}, op.DeleteParams{})
			settle(b.other)
		}).Refuse(cephtap.EIO)
		Expect(b.put(ctx, b.s, "k", "~~", op.PutParams{})).NotTo(Succeed())
		Expect(derr).NotTo(HaveOccurred())
		Expect(b.entry(ctx, "k").PendingRemoval).To(BeTrue())
		Expect(b.head(ctx, "k").Exists).To(BeFalse())
	})

	It("names no version when the DELETE of its last one stops before it replays", func(ctx SpecContext) {
		b := newBehind(ctx)
		gone["its first writer died"](b, ctx, "k")
		at := b.tap.On(cephtap.Reads, cephtap.Calls("bucket_read_olh_log")).Skip(1).Refuse(cephtap.EIO)
		_, _ = b.s.DeleteObject(ctx, b.rec, meta.ObjKey{Name: "k", Instance: "m"}, op.DeleteParams{}) //nolint:errcheck // the unlink landed
		settle(b.s)
		Expect(at.Hits()).To(Equal(1))
		h := b.head(ctx, "k")
		Expect(string(h.Attrs[meta.AttrOLHIDTag])).To(Equal(b.entry(ctx, "k").Tag))
		Expect(h.Attrs).NotTo(HaveKey(meta.AttrOLHInfo))
		b.expire(ctx, "k")
		Expect(b.wrong(ctx, "k", true, b.write(ctx, "k", "~~"))).To(BeEmpty())
	})

	It("reads as a write that links it under the tag its head had before another's repair", func(ctx SpecContext) {
		b := newBehind(ctx)
		gone["its first writer died"](b, ctx, "k")
		var others []error
		b.tap.On(cephtap.Writes, cephtap.Calls("bucket_link_olh")).Before(func(ctx context.Context, _ cephtap.Op) {
			others = append(others, b.put(ctx, b.other, "k", "~~~", op.PutParams{}))
			for _, id := range []string{"~~~", "m"} {
				_, err := b.other.DeleteObject(ctx, b.rec, meta.ObjKey{Name: "k", Instance: id}, op.DeleteParams{})
				settle(b.other)
				others = append(others, err)
			}
		}).Send()
		var err error
		sent := b.sent(func() { err = b.put(ctx, b.s, "k", "~~", op.PutParams{}) })
		Expect(err).NotTo(HaveOccurred())
		Expect(sent[len(sent)-1]).To(Equal("write bucket_trim_olh_log"), "%q", sent)
		Expect(others).To(HaveExactElements(BeNil(), BeNil(), BeNil()))
		Expect(b.wrong(ctx, "k", true, "~~")).To(BeEmpty())
	})

	It("costs a write whose link fails one read, and leaves no head of its own", func(ctx SpecContext) {
		b := newBehind(ctx)
		b.tap.On(cephtap.Writes, cephtap.Calls("bucket_link_olh")).Refuse(cephtap.EIO)
		var err error
		sent := b.sent(func() { err = b.put(ctx, b.s, "k", "~~", op.PutParams{}) })
		Expect(err).To(HaveOccurred())
		link := slices.Index(sent, "write bucket_link_olh")
		Expect(sent[link : link+4]).To(Equal([]string{"write bucket_link_olh", "write", "read bi_get", "write obj_check_attrs_prefix"}))
		Expect(b.head(ctx, "k").Exists).To(BeFalse())
	})

	It("loses the versions a DELETE by id names, and shows the next", func(ctx SpecContext) {
		b := newBehind(ctx)
		for _, by := range []string{"rgw-go", "radosgw"} {
			for _, versions := range [][]string{{"m"}, {"l", "m"}, {"l", "m", ""}} {
				name := fmt.Sprintf("%s, %q", by, versions)
				ids := map[string]bool{}
				var order []string
				for _, v := range versions {
					b.other.StopAfterOLHLinkForTest(true)
					_, err := b.writeOn(ctx, b.other, name, v)
					b.other.StopAfterOLHLinkForTest(false)
					Expect(err).NotTo(HaveOccurred())
					for _, e := range b.versions(ctx, name) {
						if !ids[e.Key.Instance] {
							ids[e.Key.Instance], order = true, append(order, e.Key.Instance)
						}
					}
				}
				b.expire(ctx, name)
				b.removeHead(ctx, name)
				b.headGone(ctx, name, order[len(order)-1])
				for i, id := range slices.Backward(order) {
					if by == "radosgw" && i == len(order)-1 {
						// Its replay cannot read the log, and leaves the version's data.
						Expect(b.radosgwDelete(ctx, name, id)).To(Succeed(), name)
						Expect(b.current(ctx, name)).To(HaveEach("404"), name)
						continue
					}
					_, err := b.s.DeleteObject(ctx, b.rec, meta.ObjKey{Name: name, Instance: id}, op.DeleteParams{})
					Expect(err).NotTo(HaveOccurred(), name)
					settle(b.s)
					Expect(b.versions(ctx, name)).To(HaveLen(i), name)
					st, err := b.other.StatObject(ctx, b.rec, meta.ObjKey{Name: name, Instance: id})
					Expect(err).NotTo(HaveOccurred())
					Expect(st.Exists).To(BeFalse(), "%s: %s is stored", name, id)
					next := "404"
					if i > 0 {
						next = order[i-1]
					}
					Expect(b.wrong(ctx, name, true, next)).To(BeEmpty())
				}
				if by == "radosgw" && len(order) == 1 {
					// Nothing is left to delete, and the next write carries it out.
					Expect(b.wrong(ctx, name, true, b.write(ctx, name, "~~"))).To(BeEmpty())
				} else {
					Expect(b.head(ctx, name).Exists).To(BeFalse(), name)
					Expect(b.entry(ctx, name)).To(BeZero(), name)
				}
				for _, id := range order {
					st, err := b.other.StatObject(ctx, b.rec, meta.ObjKey{Name: name, Instance: id})
					Expect(err).NotTo(HaveOccurred())
					Expect(st.Exists).To(BeFalse(), "%s: %s is stored", name, id)
				}
			}
		}
	})

	It("keeps no version a DELETE by id took, whatever lands before each request of the two", func(ctx SpecContext) {
		b := newBehind(ctx)
		del := func(s *driver.Store) func(ctx context.Context, name, id string) error {
			return func(ctx context.Context, name, id string) error {
				_, err := s.DeleteObject(ctx, b.rec, meta.ObjKey{Name: name, Instance: id}, op.DeleteParams{})
				settle(s)
				return err
			}
		}
		stored := func(ctx context.Context, name, id string) bool {
			GinkgoHelper()
			st, err := b.other.StatObject(ctx, b.rec, meta.ObjKey{Name: name, Instance: id})
			Expect(err).NotTo(HaveOccurred())
			return st.Exists || slices.ContainsFunc(b.versions(ctx, name), func(e op.ObjectEntry) bool { return e.Key.Instance == id })
		}
		var wrong []string
		// sweep runs beside before each request of act in turn, on a key a time.
		// beside returns the version it took and what it wrote.
		sweep := func(what string, act func(name string) error, takes string, reads []string, beside func(ctx context.Context, name string) (took, wrote string, err error)) {
			GinkgoHelper()
			for k := 0; ; k++ {
				name := fmt.Sprintf("%s at %d", what, k)
				gone["its first writer died"](b, ctx, name)
				var took, wrote string
				var berr error
				at := b.tap.On(b.toBucket).Skip(k).MayTakeNone().Before(func(ctx context.Context, _ cephtap.Op) { took, wrote, berr = beside(ctx, name) }).Send()
				var aerr error
				trace := b.sent(func() { aerr = act(name) })
				Expect(aerr).NotTo(HaveOccurred(), name)
				at.Disarm()
				Expect(berr).NotTo(HaveOccurred(), name)
				wants := slices.Clone(reads)
				if wrote != "" {
					wants = []string{wrote}
					if takes == "" {
						wants = append(wants, reads...)
					}
				}
				if took != "" {
					wants = slices.DeleteFunc(wants, func(id string) bool { return id == took })
				}
				if len(wants) == 0 {
					wants = []string{"404", "m"}
				}
				if w := b.wrong(ctx, name, !strings.Contains(what, "radosgw"), wants...); w != "" && b.head(ctx, name).Exists {
					wrong = append(wrong, fmt.Sprintf("%s, after %q", w, trace))
				}
				if takes != "" && len(b.versions(ctx, name)) == 0 && b.head(ctx, name).Exists {
					wrong = append(wrong, name+": an OLH head is left of no version")
				}
				for _, id := range []string{took, takes} {
					if id != "" && stored(ctx, name, id) {
						wrong = append(wrong, name+": "+id+" is there")
					}
				}
				if at.Hits() == 0 {
					return
				}
			}
		}
		for by, remove := range map[string]func(ctx context.Context, name, id string) error{"rgw-go": del(b.other), "radosgw": b.radosgwDelete} {
			// radosgw's replay between the PUT's and its trim takes the link of a
			// version that sorts before the PUT's again, on any key with both in its
			// log (docs/differences.md, "A replay compares each link with the epoch of
			// the last link it took").
			instance := map[string]string{"rgw-go": "~~", "radosgw": "!"}[by]
			put := func(name string) error { return b.put(ctx, b.s, name, instance, op.PutParams{}) }
			for _, id := range []string{"m", instance} {
				sweep(fmt.Sprintf("a PUT, %s's DELETE of %s", by, id), put, "", []string{instance}, func(ctx context.Context, name string) (string, string, error) {
					if !slices.ContainsFunc(b.versions(ctx, name), func(e op.ObjectEntry) bool { return e.Key.Instance == id }) {
						return "", "", nil
					}
					return id, "", remove(ctx, name, id)
				})
			}
		}
		for what, act := range map[string]func(ctx context.Context, name string) (string, string, error){
			"rgw-go's PUT": func(ctx context.Context, name string) (string, string, error) {
				return "", "~~", b.put(ctx, b.other, name, "~~", op.PutParams{})
			},
			"radosgw's PUT": func(ctx context.Context, name string) (string, string, error) {
				id, _ := b.radosgwPut(ctx, name) //nolint:errcheck // refused while the head is gone
				return "", id, nil
			},
			"radosgw's DELETE": func(ctx context.Context, name string) (string, string, error) {
				return "", "", b.radosgwDelete(ctx, name, "m")
			},
			"a GET by each": func(ctx context.Context, name string) (string, string, error) {
				b.current(ctx, name)
				return "", "", nil
			},
		} {
			sweep("a DELETE, "+what, func(name string) error { return del(b.s)(ctx, name, "m") }, "m", []string{"404"}, act)
		}
		Expect(wrong).To(BeEmpty())
	})

	It("keeps a radosgw's PUT that stops before any of its requests while a DELETE by id takes the last version", func(ctx SpecContext) {
		b := newBehind(ctx)
		var wrong []string
		for _, status := range []types.BucketVersioningStatus{types.BucketVersioningStatusEnabled, types.BucketVersioningStatusSuspended} {
			b.versioning(ctx, status)
			null := status == types.BucketVersioningStatusSuspended
			first := string(status) + " alone"
			gone["its first writer died"](b, ctx, first)
			from := len(b.gw.Calls())
			_, _ = b.radosgwPut(ctx, first) //nolint:errcheck // refused where versioning is enabled
			calls := slices.DeleteFunc(b.gw.Calls()[from:], func(c rgwpause.Call) bool { return c.Pool != b.index && c.Pool != b.data })
			Expect(calls).NotTo(BeEmpty())
			nth, kept := map[meta.Pool]int{}, 0
			for i, c := range calls {
				nth[c.Pool]++
				name := fmt.Sprintf("%s, before request %d, %s", status, i, c)
				gone["its first writer died"](b, ctx, name)
				h := b.gw.Hold(rgwpause.At{Pool: c.Pool, Nth: nth[c.Pool]})
				var id string
				done := make(chan error, 1)
				go func() {
					var err error
					id, err = b.radosgwPut(ctx, name)
					done <- err
				}()
				Expect(h.Reached(ctx)).Error().NotTo(HaveOccurred(), name)
				_, err := b.s.DeleteObject(ctx, b.rec, meta.ObjKey{Name: name, Instance: "m"}, op.DeleteParams{})
				Expect(err).NotTo(HaveOccurred(), name)
				settle(b.s)
				Expect(h.Release()).To(Succeed())
				var perr error
				Eventually(done).WithContext(ctx).WithTimeout(30 * time.Second).Should(Receive(&perr))
				if perr == nil {
					kept++
					key := meta.ObjKey{Name: name, Instance: id}
					if null {
						key.Instance = meta.NullInstance
					} else if w := b.wrong(ctx, name, false, id); w != "" {
						wrong = append(wrong, w)
					}
					st, serr := b.other.StatObject(ctx, b.rec, key)
					Expect(serr).NotTo(HaveOccurred())
					if !st.Exists {
						wrong = append(wrong, name+": radosgw's PUT is lost")
					}
				}
				want := b.write(ctx, name, "~~")
				if w := b.wrong(ctx, name, false, want); w != "" {
					wrong = append(wrong, "the next write of "+w)
				}
				st, err := b.other.StatObject(ctx, b.rec, meta.ObjKey{Name: name, Instance: "m"})
				Expect(err).NotTo(HaveOccurred())
				if st.Exists {
					wrong = append(wrong, name+": m is stored")
				}
			}
			Expect(kept).To(BeNumerically(">", 0), string(status))
		}
		Expect(wrong).To(BeEmpty())
	})

	It("keeps the null data a radosgw wrote to it since", func(ctx SpecContext) {
		b := newBehind(ctx)
		names := []string{"deleted", "written"}
		for _, name := range names {
			gone["its first writer died"](b, ctx, name)
		}
		b.versioning(ctx, types.BucketVersioningStatusSuspended)
		for _, name := range names {
			Expect(b.radosgwPut(ctx, name)).Error().NotTo(HaveOccurred())
		}
		b.versioning(ctx, types.BucketVersioningStatusEnabled)
		_, err := b.s.DeleteObject(ctx, b.rec, meta.ObjKey{Name: "deleted", Instance: "m"}, op.DeleteParams{})
		Expect(err).NotTo(HaveOccurred())
		settle(b.s)
		b.write(ctx, "written", "~~")
		for _, name := range names {
			b.current(ctx, name)
			st, err := b.other.StatObject(ctx, b.rec, meta.ObjKey{Name: name, Instance: meta.NullInstance})
			Expect(err).NotTo(HaveOccurred())
			Expect([]any{st.Exists, st.Size}).To(Equal([]any{true, uint64(len("radosgw"))}), name)
		}
	})

	It("keeps null data on a head that a replay has written under another tag from a removal in the entry's log", func(ctx SpecContext) {
		b := newBehind(ctx)
		b.write(ctx, "k", "m")
		susp := *b.rec
		susp.Info.Flags |= meta.BucketVersionsSuspended
		null := meta.ObjKey{Name: "k", Instance: meta.NullInstance}
		put := func(body string) {
			GinkgoHelper()
			_, err := b.other.PutObject(ctx, &susp, meta.ObjKey{Name: "k"}, strings.NewReader(body), op.PutParams{Attrs: b.attrs(), Size: int64(len(body))})
			Expect(err).NotTo(HaveOccurred())
			settle(b.other)
		}
		put("old")
		trims := b.beside.On(cephtap.Calls("bucket_trim_olh_log")).Every().Refuse(cephtap.EIO)
		_, _ = b.other.DeleteObject(ctx, b.rec, null, op.DeleteParams{}) //nolint:errcheck // the removal was carried out
		settle(b.other)
		trims.Disarm()
		Expect(trims.Hits()).To(BeNumerically(">", 0))
		b.removeHead(ctx, "k")
		put("later")
		// No request is known to leave this head: the tag and version of an OLH that
		// the entry has since left behind.
		w := radosclient.NewWriteOp()
		w.SetXattr(meta.AttrOLHIDTag, []byte("another"))
		w.SetXattr(meta.AttrOLHVer, []byte("9"))
		b.edit(ctx, b.data, b.rec.Info.Bucket.Marker+"_k", w)

		_, err := b.s.DeleteObject(ctx, b.rec, meta.ObjKey{Name: "k", Instance: "m"}, op.DeleteParams{})
		Expect(err).NotTo(HaveOccurred())
		settle(b.s)
		st, err := b.other.StatObject(ctx, b.rec, null)
		Expect(err).NotTo(HaveOccurred())
		Expect([]any{st.Exists, st.Size}).To(Equal([]any{true, uint64(len("later"))}))
	})

	It("is taken by two writers, whichever two of their requests they stop between", func(ctx SpecContext) {
		b := newBehind(ctx)
		var wrong []string
		for k, more := 0, true; more; k++ {
			more = false
			for j := 0; ; j++ {
				name := fmt.Sprintf("the first at %d, the second at %d", k, j)
				gone["its first writer died"](b, ctx, name)
				gate := b.beside.On(b.toBucket).Skip(j).MayTakeNone().Hold()
				done := make(chan error, 1)
				var held *cephtap.Held
				at := b.tap.On(b.toBucket).Skip(k).MayTakeNone().Before(func(ctx context.Context, _ cephtap.Op) {
					go func() { done <- b.put(ctx, b.other, name, "~~~", op.PutParams{}) }()
					for len(gate.Held()) == 0 && len(done) == 0 && ctx.Err() == nil {
						time.Sleep(time.Millisecond)
					}
					if h := gate.Held(); len(h) > 0 {
						held = h[0]
					}
				}).Send()
				Expect(b.put(ctx, b.s, name, "~~", op.PutParams{})).To(Succeed(), name)
				at.Disarm()
				if held != nil {
					held.Send()
				}
				gate.Open()
				Expect(gate.Hits()).To(BeNumerically("<=", 1))
				if at.Hits() == 0 {
					break
				}
				more = true
				Eventually(done).WithContext(ctx).WithTimeout(30*time.Second).Should(Receive(BeNil()), name)
				if w := b.wrong(ctx, name, true, "~~", "~~~"); w != "" {
					wrong = append(wrong, w)
				}
				if held == nil {
					break
				}
			}
		}
		Expect(wrong).To(BeEmpty())
	})
})
