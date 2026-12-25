// Package cephsched runs requests of rgw-go's gateways side by side on a real
// cluster in an order drawn from a seed, one RADOS operation at a time, many
// such schedules at once, and says what each left.
//
// A schedule runs in a testing/synctest bubble. The bubble knows when every
// goroutine of the schedule waits, so the scheduler sees every operation that
// could be sent next, whichever goroutine asks for it: a request's, one of a
// request's parallel reads, or a bucket index completion that a gateway sends
// after it has answered. It draws one, lets it reach Ceph, and waits until all
// is quiet again. The operations are the real client's and so are their
// results. The scheduler holds them through cephtap, in which a schedule can
// also have one sent twice, late or not at all.
//
// The clock of the bubble is virtual: a step takes a millisecond of it, and else
// only what the schedule sleeps moves it, while the OSDs' clocks run on. A schedule that compares a
// time of the gateway's with one of an OSD's moves the gateway's by half a
// minute or more, or brings it level with Sched.CatchUp, and else leaves it.
//
// The Lane is what a schedule leaves behind for the next one: a site in the
// run's pools, of which one schedule at a time has the use.
//
//	report := cephsched.Run(cephsched.Config{
//		Client: cephlink.Cluster(), AtOnce: 32, Seeds: 200,
//		Stage: func(c radosclient.Cluster) cephsched.Lane { ... },
//	})
//	Expect(report.Err()).NotTo(HaveOccurred())
package cephsched
