// Package cephtap wraps the real Ceph client, so that a spec can disturb or
// record the operations a gateway sends to a real cluster.
//
// A spec picks operations with Tap.On and gives each pick one power: hold
// them, send them late or twice, refuse them with an error Ceph or its client
// gives, or send them and lose the reply. A Hook of the spec's own can run
// before an operation is sent and after it has landed. Tap.Record writes
// operations down. Nothing else can be done to one: the wrapper never answers with data,
// nor with a success Ceph did not give. An operation no pick takes goes
// through as it is, and its results are what the client left in it.
//
// A gateway dies by its connection, which must be its own, since every other
// spec of the process shares the run's. A sweep that ends once k is past the
// gateway's last write:
//
//	t := cephtap.New(own)
//	death := t.On(cephtap.Writes).Skip(k - 1).MayTakeNone().
//		Before(func(context.Context, cephtap.Op) { Expect(t.Direct.Close()).To(Succeed()) }).Send()
//
// That write and all that follow it fail in the client with
// radosclient.ErrClosed, and none lands. death.Hits() is 0 for the gateway that
// lived.
//
// A disturbance that never happened must not pass for one that did no harm. So
// a spec fails when a pick took fewer operations than it was armed for, held
// one until the spec ended or its caller gave up, never sent a late one, or did
// not run its After.
// Pick.MayTakeNone, Gate.Open and Pick.MayNotLand say that one of these is
// meant.
package cephtap
