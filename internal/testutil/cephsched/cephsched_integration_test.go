//go:build integration

package cephsched_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsched"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

const none = radosclient.OpFlagNone

func must(err error) {
	if err != nil {
		panic(err)
	}
}

var _ = Describe("Run on a cluster", cephtest.CheckCluster, func() {
	// run has each lane keep to a namespace of its own. fn gets it through the
	// tap, and past it.
	run := func(ctx context.Context, cfg cephsched.Config, fn func(s *cephsched.Sched, p, past radosclient.Pool) cephsched.Outcome) *cephsched.Report {
		GinkgoHelper()
		cfg.Client = cephlink.Cluster()
		cfg.Stage = func(c radosclient.Cluster) cephsched.Lane {
			ns := cephtest.Namespace()
			direct, err := cfg.Client.Pool(ctx, cephtest.RunPool(), ns)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(direct.Close)
			tap := cephtap.New(c)
			kept, err := c.Pool(ctx, cephtest.RunPool(), ns)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(kept.Close) // once the run is over
			return cephsched.Lane{
				Tap: tap,
				Run: func(s *cephsched.Sched) cephsched.Outcome {
					p, err := tap.Pool(context.Background(), cephtest.RunPool(), ns)
					must(err)
					past, err := c.Pool(context.Background(), cephtest.RunPool(), ns)
					must(err)
					s.Close(func() {
						must(p.Close())
						must(past.Close())
					})
					return fn(s, p, past)
				},
				Clean: func() error {
					rm := radosclient.NewWriteOp()
					rm.Remove()
					_, err := direct.Write(ctx, "o", rm, none)
					if errors.Is(err, radosclient.ErrNotFound) {
						return nil
					}
					return err
				},
			}
		}
		return cephsched.Run(cfg)
	}
	appends := func(p radosclient.Pool, what ...string) func(ctx context.Context) error {
		return func(ctx context.Context) error {
			for _, data := range what {
				w := radosclient.NewWriteOp()
				w.Append([]byte(data))
				if _, err := p.Write(ctx, "o", w, none); err != nil {
					return err
				}
			}
			return nil
		}
	}
	read := func(ctx context.Context, p radosclient.Pool) (data string, mtime time.Time) {
		op := radosclient.NewReadOp()
		st, r := op.Stat(), op.Read(0, 64)
		_, err := p.Read(ctx, "o", op, none)
		must(err)
		return string(r.Data), st.ModTime
	}

	It("has the OSD carry out the operations in the order drawn, every order of them, and the same for the same seed", func(ctx SpecContext) {
		rep := run(ctx, cephsched.Config{AtOnce: 8, Seeds: 200}, func(s *cephsched.Sched, p, past radosclient.Pool) cephsched.Outcome {
			s.Go("a", appends(p, "1", "2"))
			s.Go("b", appends(p, "3", "4"))
			var sent []string
			s.AfterStep(func(st cephsched.Step) {
				if cephsched.Sends(cephtap.Writes)(st) {
					data, _ := read(context.Background(), past)
					sent = append(sent, data)
				}
			})
			s.Rest()
			data, _ := read(context.Background(), past)
			Expect(sent).To(HaveLen(4))
			for i, was := range sent {
				Expect(data).To(HavePrefix(was))
				Expect(was).To(HaveLen(i+1), "each step stores one")
			}
			return cephsched.Outcome{Line: data, Faults: []cephsched.Fault{{Kind: data}}}
		})
		Expect(rep.Err()).NotTo(HaveOccurred())
		Expect(rep.Kinds()).To(HaveLen(6))
		Expect(rep.Replays).To(Equal(200))
	})

	It("names in the trace the operation that Ceph refused, and only that one", func(ctx SpecContext) {
		rep := run(ctx, cephsched.Config{Seeds: 1, AtOnce: 1}, func(s *cephsched.Sched, p, _ radosclient.Pool) cephsched.Outcome {
			create := func(ctx context.Context) error {
				w := radosclient.NewWriteOp()
				w.Create(true)
				_, err := p.Write(ctx, "o", w, none)
				return err
			}
			s.Go("a", create)
			s.Go("b", create)
			s.Rest()
			s.Go("c", appends(p, "x"))
			s.Rest()
			var refused []string
			for i, st := range s.Taken() {
				Expect(st.At).To(Equal(i + 1))
				refused = append(refused, st.Refused)
			}
			Expect(refused).To(ConsistOf("", "", "", "", "", "file exists"))
			return cephsched.Outcome{}
		})
		Expect(rep.Err()).NotTo(HaveOccurred())
		Expect(rep.Last.Trace).To(ConsistOf("a: begins", "b: begins", "c: begins", "c: write o",
			MatchRegexp("^[ab]: write o$"), MatchRegexp("^[ab]: write o -> file exists$")))
	})

	It("holds a read as it holds a write, so that it sees what the others stored meanwhile", func(ctx SpecContext) {
		rep := run(ctx, cephsched.Config{Seeds: 1, AtOnce: 1}, func(s *cephsched.Sched, p, _ radosclient.Pool) cephsched.Outcome {
			must(appends(p, "old ")(context.Background()))
			var saw string
			a := s.Go("a", func(ctx context.Context) error {
				saw, _ = read(ctx, p)
				return nil
			})
			b := s.Go("b", appends(p, "new"))
			Expect(s.Until(a, cephsched.Sends(cephtap.Reads))).To(BeTrue())
			Expect(s.Until(b, func(cephsched.Step) bool { return false })).To(BeFalse())
			s.Rest()
			return cephsched.Outcome{Line: saw}
		})
		Expect(rep.Err()).NotTo(HaveOccurred())
		Expect(rep.Last.Line).To(Equal("old new"))
	})

	It("sends nothing for a request whose context ended while the operation was held", func(ctx SpecContext) {
		rep := run(ctx, cephsched.Config{Seeds: 1, AtOnce: 1}, func(s *cephsched.Sched, p, past radosclient.Pool) cephsched.Outcome {
			a := s.Go("a", func(ctx context.Context) error {
				ctx, cancel := context.WithTimeout(ctx, time.Second)
				defer cancel()
				return appends(p, "late")(ctx)
			})
			b := s.Go("b", appends(p, "data"))
			Expect(s.Until(a, cephsched.Sends(cephtap.Writes))).To(BeTrue())
			time.Sleep(2 * time.Second)
			Expect(s.Until(b, func(cephsched.Step) bool { return false })).To(BeFalse())
			s.Rest()
			Expect(a.Err).To(MatchError(context.DeadlineExceeded))
			data, _ := read(context.Background(), past)
			return cephsched.Outcome{Line: data}
		})
		Expect(rep.Err()).NotTo(HaveOccurred())
		Expect(rep.Last.Line).To(Equal("data"))
	})

	It("keeps the schedule's clock at or after what the OSD has stamped", func(ctx SpecContext) {
		rep := run(ctx, cephsched.Config{Seeds: 1, AtOnce: 1}, func(s *cephsched.Sched, _, past radosclient.Pool) cephsched.Outcome {
			must(appends(past, "x")(context.Background()))
			_, stamped := read(context.Background(), past)
			s.CatchUp()
			Expect(time.Now()).NotTo(BeTemporally("<", stamped.Truncate(time.Second)))
			Expect(time.Now()).To(BeTemporally("~", stamped, time.Minute))
			return cephsched.Outcome{}
		})
		Expect(rep.Err()).NotTo(HaveOccurred())
	})

	It("lists, for the schedule, what is stored", func(ctx SpecContext) {
		rep := run(ctx, cephsched.Config{Seeds: 1, AtOnce: 1}, func(_ *cephsched.Sched, _, p radosclient.Pool) cephsched.Outcome {
			must(appends(p, "x")(context.Background()))
			var found []string
			take := func(oid, _ string) error {
				found = append(found, oid)
				return nil
			}
			must(p.ListObjects(context.Background(), take))
			_, more, err := p.ListObjectsFrom(context.Background(), "", 10, take)
			must(err)
			Expect(more).To(BeFalse())
			stop := errors.New("enough")
			Expect(p.ListObjects(context.Background(), func(string, string) error { return stop })).To(MatchError(stop))
			slices.Sort(found)
			return cephsched.Outcome{Line: strings.Join(found, " ")}
		})
		Expect(rep.Err()).NotTo(HaveOccurred())
		Expect(rep.Last.Line).To(Equal("o o"))
	})
})
