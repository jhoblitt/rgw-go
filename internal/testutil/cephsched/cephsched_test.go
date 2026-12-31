package cephsched_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsched"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
)

// The schedules here send nothing: a pause (Sched.Wait) is held and drawn as an
// operation is.
var _ = Describe("Run", func() {
	run := func(cfg cephsched.Config, fn func(s *cephsched.Sched) cephsched.Outcome) *cephsched.Report {
		GinkgoHelper()
		cfg.AtOnce = max(cfg.AtOnce, 1)
		cfg.Stage = func(c radosclient.Cluster) cephsched.Lane { return cephsched.Lane{Tap: cephtap.New(c), Run: fn} }
		return cephsched.Run(cfg)
	}
	// paused is an actor that waits out n pauses and writes down each.
	paused := func(s *cephsched.Sched, name string, n int, to *[]string) *cephsched.Actor {
		return s.Go(name, func(ctx context.Context) error {
			for i := range n {
				if err := s.Wait(ctx, fmt.Sprint("pause ", i)); err != nil {
					return err
				}
				*to = append(*to, fmt.Sprint(name, i))
			}
			return nil
		})
	}
	line := func(done []string, faults ...cephsched.Fault) cephsched.Outcome {
		return cephsched.Outcome{Line: strings.Join(done, " "), Faults: faults}
	}

	It("comes to every order of two requests' steps by the even draw, by the ranked one to those with few turns, and to the same one from the same seed", func() {
		var mu sync.Mutex
		lines := map[uint64]string{}
		orders := []map[string]bool{{}, {}}
		for range 2 {
			rep := run(cephsched.Config{AtOnce: 8, Seeds: 400}, func(s *cephsched.Sched) cephsched.Outcome {
				var done []string
				paused(s, "a", 2, &done)
				paused(s, "b", 2, &done)
				s.Rest()
				out := line(done)
				mu.Lock()
				defer mu.Unlock()
				if was, ok := lines[s.Seed()]; ok && was != out.Line {
					out.Faults = append(out.Faults, cephsched.Fault{Kind: "ANOTHER", What: was})
				}
				lines[s.Seed()] = out.Line
				orders[s.Seed()%2][out.Line] = true
				return out
			})
			Expect(rep.Err()).NotTo(HaveOccurred())
			Expect(rep.Schedules).To(Equal(400))
			Expect(rep.Replays).To(Equal(8))
			Expect(rep.Kinds()).To(BeEmpty())
		}
		Expect(orders[0]).To(HaveLen(6), "of the even draw")
		Expect(orders[1]).To(And(HaveKey("a0 a1 b0 b1"), HaveKey("b0 b1 a0 a1"), HaveKey("a0 b0 b1 a1"), HaveKey("b0 a0 a1 b1")), "of the ranked draw")
	})

	It("runs every request to its end, however many steps there are", func() {
		rep := run(cephsched.Config{AtOnce: 2, Seeds: 4}, func(s *cephsched.Sched) cephsched.Outcome {
			var done []string
			for _, name := range []string{"a", "b", "c"} {
				paused(s, name, 20, &done)
			}
			s.Rest()
			Expect(done).To(HaveLen(60))
			return line(done)
		})
		Expect(rep.Err()).NotTo(HaveOccurred())
		Expect(rep.Steps).To(Equal(4 * 63))
	})

	It("counts as one order those that differ in what nothing can tell apart, and stops when it finds no other", func() {
		rep := run(cephsched.Config{AtOnce: 1, Seeds: 100000, Stale: 200}, func(s *cephsched.Sched) cephsched.Outcome {
			nothing := func(context.Context) error { return nil }
			s.Go("a", nothing)
			s.Go("b", nothing)
			s.Rest()
			return cephsched.Outcome{}
		})
		Expect(rep.Err()).NotTo(HaveOccurred())
		Expect(rep.Orders).To(Equal(1))
		Expect(rep.Schedules).To(Equal(201))
	})

	It("runs one request to a step, and past it, and holds what else there is", func() {
		rep := run(cephsched.Config{Seeds: 1}, func(s *cephsched.Sched) cephsched.Outcome {
			var done []string
			a, b := paused(s, "a", 3, &done), paused(s, "b", 1, &done)
			at := func(st cephsched.Step) bool { return st.Wait == "pause 1" }
			Expect(s.Until(a, at)).To(BeTrue())
			Expect(done).To(Equal([]string{"a0"}))
			Expect(s.Past(a, at)).To(BeTrue())
			Expect(done).To(Equal([]string{"a0", "a1"}))
			Expect(s.Past(b, at)).To(BeFalse(), "b has no such step")
			Expect(b.Done).To(BeTrue())
			Expect(s.Let(a)).To(BeTrue())
			Expect(s.Let(a)).To(BeFalse(), "a has answered")
			Expect([]int{a.Began, a.Ended, b.Began, b.Ended}).To(Equal([]int{1, 6, 4, 5}))
			return line(done)
		})
		Expect(rep.Err()).NotTo(HaveOccurred())
		Expect(rep.Last.Line).To(Equal("a0 a1 b0 a2"))
		Expect(rep.Last.Trace).To(HaveExactElements("a: begins", "a: pause 0", "a: pause 1", "b: begins", "b: pause 0", "a: pause 2"))
	})

	It("begins a request only when it may, and lets one that dies take no step after", func() {
		rep := run(cephsched.Config{AtOnce: 4, Seeds: 100}, func(s *cephsched.Sched) cephsched.Outcome {
			var done []string
			first := paused(s, "first", 1, &done)
			second := paused(s, "second", 1, &done)
			second.When = func() bool { return first.Done }
			dies := paused(s, "dies", 5, &done)
			dies.Dies = new(3)
			s.Rest()
			Expect(done).To(ContainElements("dies0", "dies1"))
			Expect(done).NotTo(ContainElement("dies2"))
			Expect(dies.Done).To(BeFalse())
			Expect(first.Ended).To(BeNumerically("<", second.Began))
			s.Close(func() { Expect(dies.Done).To(BeTrue(), "it answers before what it uses is closed") })
			return line(done)
		})
		Expect(rep.Err()).NotTo(HaveOccurred())
	})

	It("holds one that died after the schedule's last step, its context at an end", func() {
		rep := run(cephsched.Config{Seeds: 1}, func(s *cephsched.Sched) cephsched.Outcome {
			var done []string
			dies := s.Go("dies", func(ctx context.Context) error {
				bounded, cancel := context.WithTimeout(ctx, time.Second)
				defer cancel()
				err := s.Wait(bounded, "a while")
				done = append(done, "waited")
				err = errors.Join(err, s.Wait(ctx, "the next"))
				done = append(done, "went on")
				return err
			})
			dies.Dies = new(1)
			s.Rest()
			time.Sleep(2 * time.Second)
			paused(s, "later", 1, &done)
			s.Rest()
			Expect(done).To(Equal([]string{"later0"}))
			return line(done)
		})
		Expect(rep.Err()).NotTo(HaveOccurred())
	})

	It("runs one request up to where it dies, and no further", func() {
		rep := run(cephsched.Config{Seeds: 1}, func(s *cephsched.Sched) cephsched.Outcome {
			var done []string
			dies := paused(s, "dies", 5, &done)
			dies.Dies = new(3)
			Expect(s.Until(dies, func(cephsched.Step) bool { return false })).To(BeFalse())
			Expect(done).To(Equal([]string{"dies0", "dies1"}))
			Expect(dies.Done).To(BeFalse())
			return line(done)
		})
		Expect(rep.Err()).NotTo(HaveOccurred())
	})

	It("lets the clock run for a request that waits for a time, and ends the wait of one whose context ends", func() {
		rep := run(cephsched.Config{Seeds: 1}, func(s *cephsched.Sched) cephsched.Outcome {
			var slept time.Duration
			start := time.Now()
			a := s.Go("a", func(context.Context) error {
				time.Sleep(time.Minute)
				slept = time.Since(start)
				return nil
			})
			s.Rest()
			Expect(a.Done).To(BeTrue())
			Expect(slept).To(Equal(time.Minute))
			Expect(time.Since(start)).To(BeNumerically(">", slept), "a step takes time")

			b := s.Go("b", func(ctx context.Context) error {
				ctx, cancel := context.WithTimeout(ctx, time.Second)
				defer cancel()
				return s.Wait(ctx, "for good")
			})
			Expect(s.Until(b, func(st cephsched.Step) bool { return st.Wait == "for good" })).To(BeTrue())
			time.Sleep(2 * time.Second)
			s.Rest()
			Expect(b.Err).To(MatchError(context.DeadlineExceeded))
			return cephsched.Outcome{}
		})
		Expect(rep.Err()).NotTo(HaveOccurred())
	})

	It("reports a fault with its schedule, which it runs again", func() {
		rep := run(cephsched.Config{AtOnce: 2, First: 1, Seeds: 40}, func(s *cephsched.Sched) cephsched.Outcome {
			var done []string
			paused(s, "a", 1, &done)
			paused(s, "b", 1, &done)
			s.Rest()
			if done[0] == "b0" {
				return line(done, cephsched.Fault{Kind: "B-FIRST", What: "b went first"})
			}
			return line(done)
		})
		Expect(rep.Err()).NotTo(HaveOccurred())
		n := rep.Kinds()["B-FIRST"]
		Expect(n).To(And(BeNumerically(">", 0), BeNumerically("<", 40)))
		Expect(rep.Replays).To(Equal(n))
		first, ok := rep.First("B-FIRST")
		Expect(ok).To(BeTrue())
		Expect(first.Line).To(Equal("b0 a0"))
		Expect(rep.String()).To(ContainSubstring("first B-FIRST, seed %d: b0 a0\n  B-FIRST: b went first\n    1 ", first.Seed))
	})

	It("counts the faults of a defect that a task is to mend apart from the others, and prints how often it met each", func() {
		rep := run(cephsched.Config{Seeds: 3}, func(s *cephsched.Sched) cephsched.Outcome {
			known := cephsched.Fault{Kind: "LOST", What: "as the task says", Known: "V1"}
			if s.Seed() == 1 {
				return line(nil, known, known, cephsched.Fault{Kind: "LOST", What: "as no task says"})
			}
			return line(nil, known)
		})
		Expect(rep.Err()).NotTo(HaveOccurred())
		Expect(rep.Known()).To(Equal(map[string]int{"V1 LOST": 3}))
		Expect(rep.Kinds()).To(Equal(map[string]int{"LOST": 1}))
		first, ok := rep.First("LOST")
		Expect(ok).To(BeTrue())
		Expect(first.Seed).To(Equal(uint64(1)))
		Expect(rep.String()).To(And(ContainSubstring("known: V1 LOST in 3 schedules, the first seed 0"), ContainSubstring("first LOST, seed 1:")))
		Expect(strings.Count(rep.String(), "as no task says")).To(Equal(1))
	})

	It("breaks on a schedule that its seed does not give again", func() {
		var n atomic.Int64
		rep := run(cephsched.Config{Seeds: 1}, func(s *cephsched.Sched) cephsched.Outcome {
			var done []string
			paused(s, "a", int(n.Add(1)), &done)
			s.Rest()
			return line(done)
		})
		Expect(rep.Err()).To(MatchError(ContainSubstring("seed 0, run again, was another schedule 2 steps, then 3")))
	})

	It("breaks on a panic, in the schedule or in a request of it", func() {
		for _, inside := range []bool{false, true} {
			rep := run(cephsched.Config{First: 7, Seeds: 1}, func(s *cephsched.Sched) cephsched.Outcome {
				var done []string
				paused(s, "a", 1, &done)
				s.Go("b", func(context.Context) error {
					if inside {
						panic(errors.New("oh no"))
					}
					return nil
				})
				s.Rest()
				panic(errors.New("oh no"))
			})
			Expect(rep.Err()).To(MatchError(And(ContainSubstring("seed 7: "), ContainSubstring("oh no"))))
		}
	})

	It("breaks on a schedule with no end", func() {
		rep := run(cephsched.Config{Seeds: 1}, func(s *cephsched.Sched) cephsched.Outcome {
			never := make(chan struct{})
			s.Go("a", func(context.Context) error {
				<-never
				return nil
			})
			s.Close(func() { close(never) })
			s.Rest()
			return cephsched.Outcome{}
		})
		Expect(rep.Err()).To(MatchError(ContainSubstring("nothing to let go for 10m0s")))
	})

	It("breaks on a schedule that hangs, and shows what holds it", func() {
		var free sync.Mutex
		rep := cephsched.Run(cephsched.HangAfter(cephsched.Config{AtOnce: 1, Seeds: 1, Stage: func(c radosclient.Cluster) cephsched.Lane {
			return cephsched.Lane{Tap: cephtap.New(c), Run: func(s *cephsched.Sched) cephsched.Outcome {
				a := s.Go("a", func(ctx context.Context) error {
					free.Lock()
					defer free.Unlock()
					return s.Wait(ctx, "with the lock")
				})
				s.Until(a, cephsched.Waits)
				s.Let(s.Go("b", func(context.Context) error {
					waitsForTheLock(&free)
					return nil
				}))
				return cephsched.Outcome{}
			}}
		}}, 200*time.Millisecond))
		Expect(rep.Err()).To(MatchError(And(ContainSubstring("took no step for 200ms"), ContainSubstring("waitsForTheLock"))))
	})
})

//go:noinline
func waitsForTheLock(mu *sync.Mutex) {
	mu.Lock()
	defer mu.Unlock()
}
