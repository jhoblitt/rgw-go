package cephstate

import (
	"slices"
	"time"

	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
)

// Sent is a read or a write that a gateway sent, or tried to. Its Op's Sent,
// Version and Err say what came of it.
type Sent struct{ Op cephtap.Op }

// Steps returns the operation's steps in call order, without results.
func (s Sent) Steps() []radosclient.Step { return s.Op.Steps() }

// Mtime returns the mtime a write carried, and whether it carried one.
func (s Sent) Mtime() (time.Time, bool) {
	if s.Op.Write == nil {
		return time.Time{}, false
	}
	return s.Op.Write.Mtime()
}

// Flags returns the operation's flags.
func (s Sent) Flags() radosclient.OpFlags { return s.Op.Flags }

func (c *Cluster) sent(match ...cephtap.Match) []Sent {
	var out []Sent
	ops := c.log.Ops()
	for i := range ops {
		if !slices.ContainsFunc(match, func(m cephtap.Match) bool { return !m(ops[i]) }) {
			out = append(out, Sent{ops[i]})
		}
	}
	return out
}

func last(sent []Sent) Sent {
	if len(sent) == 0 {
		return Sent{}
	}
	return sent[len(sent)-1]
}

// ReadsOf returns the reads gateways sent to the object since the counters
// were last reset, those that failed included.
func (c *Cluster) ReadsOf(pool, ns, oid string) []Sent {
	return c.sent(cephtap.Reads, c.At(pool, ns, oid))
}

// WritesTo is ReadsOf for the writes.
func (c *Cluster) WritesTo(pool, ns, oid string) []Sent {
	return c.sent(cephtap.Writes, c.At(pool, ns, oid))
}

// Reads is how many ReadsOf returns.
func (c *Cluster) Reads(pool, ns, oid string) int { return len(c.ReadsOf(pool, ns, oid)) }

// Writes is how many WritesTo returns.
func (c *Cluster) Writes(pool, ns, oid string) int { return len(c.WritesTo(pool, ns, oid)) }

// LastRead is the last of ReadsOf, without steps when there is none.
func (c *Cluster) LastRead(pool, ns, oid string) Sent { return last(c.ReadsOf(pool, ns, oid)) }

// LastWrite is the last of WritesTo, without steps when there is none.
func (c *Cluster) LastWrite(pool, ns, oid string) Sent { return last(c.WritesTo(pool, ns, oid)) }

// WriteOrder names the objects of a pool's namespace that gateways wrote since
// the counters were last reset, once for each write that succeeded, in the
// order the gateways asked for them.
func (c *Cluster) WriteOrder(pool, ns string) []string {
	var oids []string
	sent := c.sent(cephtap.Writes, cephtap.In(c.Place(pool, ns)))
	for i := range sent {
		if op := &sent[i].Op; op.Sent > 0 && op.Err == nil {
			oids = append(oids, op.OID)
		}
	}
	return oids
}

// Notifies returns the payloads gateways sent to the object's watchers since
// the counters were last reset.
func (c *Cluster) Notifies(pool, ns, oid string) [][]byte {
	var out [][]byte
	sent := c.sent(cephtap.Is(cephtap.KindNotify), c.At(pool, ns, oid))
	for i := range sent {
		out = append(out, sent[i].Op.Payload)
	}
	return out
}

// ResetCounters forgets what the gateways have sent so far.
func (c *Cluster) ResetCounters() { c.log.Clear() }
