//go:build integration

package driver

import (
	"context"
	"errors"
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// A gateway keeps a record until a notify drops it, so the notify of a change
// has to follow the change, also of one whose request does not see its end.
// The first gateway makes the change here, and both have the record cached as
// it was before.
var _ = Describe("a metadata change that the request making it saw no end of", cephtest.CheckCluster, func() {
	const (
		lim   = time.Minute
		grace = time.Second
		gone  = "404"
	)
	var (
		c             *cephstate.Cluster
		first, second *cacheGateway
		obj           sysObj
		now, since    meta.ObjVersion // the record's, and a later one
	)
	// read is the record's data and the value of its attr, gone for none.
	read := func(ctx context.Context, g *cacheGateway) string {
		GinkgoHelper()
		res, err := g.read(ctx, obj, readParams{data: true, attrs: true})
		if errors.Is(err, radosclient.ErrNotFound) {
			return gone
		}
		Expect(err).NotTo(HaveOccurred())
		return string(res.data) + string(res.attrs["user.rgw.a"])
	}
	BeforeEach(func(ctx SpecContext) {
		c = cephstate.New(ctx, cephstate.Config{})
		first, second = openCacheGateway(ctx, c), openCacheGateway(ctx, c)
		obj = sysObj{pool: c.Place("zone.rgw.meta", "root"), oid: "plain"}
		now, since = meta.ObjVersion{Ver: 1, Tag: "t"}, meta.ObjVersion{Ver: 2, Tag: "t"}
		first.watch(ctx)
		second.watch(ctx)
		Expect(first.write(ctx, obj, []byte("old"), nil, false, time.Time{}, &objv{write: now})).Error().NotTo(HaveOccurred())
		for _, g := range []*cacheGateway{first, second} {
			Expect(read(ctx, g)).To(Equal("old"))
		}
	})
	// The specs below set the wait themselves. This is the one a gateway opens
	// with, which docs/differences.md gives.
	It("is waited for 30 s after that", func() {
		Expect(first.lateWait).To(Equal(30 * time.Second))
	})
	for what, change := range map[string]struct {
		// make makes the change if the record is at version at.
		make func(ctx context.Context, at meta.ObjVersion) error
		left string
	}{
		"write": {func(ctx context.Context, at meta.ObjVersion) error {
			_, err := first.write(ctx, obj, []byte("new"), nil, false, time.Time{}, &objv{read: at})
			return err
		}, "new"},
		"change of attrs": {func(ctx context.Context, at meta.ObjVersion) error {
			return first.setAttrs(ctx, obj, map[string][]byte{"user.rgw.a": []byte("+a")}, nil, false, &objv{read: at})
		}, "old+a"},
		"removal": {func(ctx context.Context, at meta.ObjVersion) error { return first.remove(ctx, obj, &objv{read: at}) }, gone},
		"removal at RADOS's version": {func(ctx context.Context, at meta.ObjVersion) error {
			ver := c.Object("zone.rgw.meta", "root", obj.oid).Version
			if at != now {
				ver++
			}
			return first.removeAt(ctx, obj, ver)
		}, gone},
	} {
		// leave makes the change for a request that ends while the gate holds the
		// change on its way to RADOS, and returns it, held, and its answer.
		leave := func(ctx context.Context, at meta.ObjVersion, gate *cephtap.Gate) (held *cephtap.Held, made chan error) {
			GinkgoHelper()
			request, end := context.WithCancel(ctx)
			made = make(chan error, 1)
			go func() { made <- change.make(request, at) }()
			held = gate.Next(ctx)
			end()
			return held, made
		}

		toRADOS := func() cephtap.Pick { return first.tap.On(cephtap.Writes, cephtap.Object(obj.oid)) }

		It("reaches every gateway when it lands after its request ended: a "+what, func(ctx SpecContext) {
			held, made := leave(ctx, now, toRADOS().Hold())
			Consistently(ctx, made).WithTimeout(100*time.Millisecond).ShouldNot(Receive(), "its request waits for the answer")
			Expect(read(ctx, first)).To(Equal("old"))
			Expect(read(ctx, second)).To(Equal("old"))
			held.Send()
			Eventually(ctx, made).Should(Receive(Succeed()))
			Expect(read(ctx, first)).To(Equal(change.left))
			Expect(read(ctx, second)).To(Equal(change.left))
		}, NodeTimeout(lim), GracePeriod(grace))

		It("reaches every gateway when it lands and its answer is lost: a "+what, func(ctx SpecContext) {
			toRADOS().LoseReply()
			Expect(change.make(ctx, now)).To(MatchError(radosclient.ErrTimedOut))
			Expect(read(ctx, first)).To(Equal(change.left))
			Expect(read(ctx, second)).To(Equal(change.left))
		}, NodeTimeout(lim), GracePeriod(grace))

		for ended, leaves := range map[string]bool{"after its request ended": true, "in time": false} {
			It("reaches the gateway that made it when its answer and its notify are lost, "+ended+": a "+what, func(ctx SpecContext) {
				first.tap.On(cephtap.Is(cephtap.KindNotify)).Refuse(cephtap.EIO)
				request, end := context.WithCancel(ctx)
				defer end()
				toRADOS().Before(func(context.Context, cephtap.Op) {
					if leaves {
						end()
					}
				}).LoseReply()
				Expect(change.make(request, now)).To(MatchError(radosclient.ErrTimedOut))
				Expect(read(ctx, first)).To(Equal(change.left))
				Expect(read(ctx, second)).To(Equal("old"), "no notify told it")
			}, NodeTimeout(lim), GracePeriod(grace))
		}

		It("is announced though no answer comes, once the wait for it is over: a "+what, func(ctx SpecContext) {
			first.lateWait = 50 * time.Millisecond
			sent := first.tap.Record(cephtap.Is(cephtap.KindNotify))
			_, made := leave(ctx, now, toRADOS().MayNotLand().Hold())
			Expect(sent.Ops()).To(BeEmpty(), "none before that")
			Eventually(ctx, made).Should(Receive(MatchError(context.Canceled)))
			Expect(sent.Ops()).To(HaveLen(1))
		}, NodeTimeout(lim), GracePeriod(grace))

		It("is announced though no answer comes, at once when the gateway ends its waits: a "+what, func(ctx SpecContext) {
			first.lateWait = time.Hour
			sent := first.tap.Record(cephtap.Is(cephtap.KindNotify))
			gate := toRADOS().Times(2).MayNotLand().Hold()
			_, made := leave(ctx, now, gate)
			Consistently(ctx, made).WithTimeout(100 * time.Millisecond).ShouldNot(Receive())
			first.endWaits()
			Eventually(ctx, made).Should(Receive(MatchError(context.Canceled)))
			Expect(sent.Ops()).To(HaveLen(1))
			_, made = leave(ctx, now, gate)
			Eventually(ctx, made).Should(Receive(MatchError(context.Canceled)), "a request that ends later waits no more either")
			Expect(sent.Ops()).To(HaveLen(2))
		}, NodeTimeout(lim), GracePeriod(grace))

		It("costs itself and its notify when it is answered in time, itself when it is refused, and nothing for a request that has ended: a "+what, func(ctx SpecContext) {
			sent := first.tap.Record()
			ops := func() []cephtap.Kind {
				all := []cephtap.Kind{}
				for _, o := range sent.Ops() {
					all = append(all, o.Kind)
				}
				sent.Clear()
				return slices.Clip(all)
			}
			ended, end := context.WithCancel(ctx)
			end()
			Expect(change.make(ended, now)).To(MatchError(context.Canceled))
			Expect(ops()).To(BeEmpty())
			Expect(change.make(ctx, since)).To(Satisfy(radosclient.ReplyVersion))
			Expect(ops()).To(Equal([]cephtap.Kind{cephtap.KindWrite}))
			held, made := leave(ctx, since, toRADOS().Hold())
			held.Send()
			Eventually(ctx, made).Should(Receive(Satisfy(radosclient.ReplyVersion)))
			Expect(ops()).To(Equal([]cephtap.Kind{cephtap.KindWrite}))
			Expect(change.make(ctx, now)).To(Succeed())
			Expect(ops()).To(Equal([]cephtap.Kind{cephtap.KindWrite, cephtap.KindNotify}))
		}, NodeTimeout(lim), GracePeriod(grace))
	}
})
