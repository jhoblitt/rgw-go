package policy

import (
	"math"
	"sync/atomic"
)

// requestSteps is how many steps matching may take for all the evaluations of
// one request, beside what ownSteps gives each. A step is about what it costs
// to compare one byte of a pattern with one of a value, 1 to 9 ns.
const requestSteps = 1 << 27

// ownSteps is how many steps an evaluation may take for each byte of its policy
// before it draws on its request's. Patterns as policies have them take 1 to 19
// on values of 1000 bytes, and those made to be slow from 50 up.
const ownSteps = 16

// freeSteps is how many steps of their own all the evaluations of one request may
// take, since a DeleteObjects has one or two for each key and policy. 1000
// evaluations of 200 KB never need as many, and those of the largest policy, 1 MiB,
// may take 3 for each byte of it. Resources as policies have them take 1 to 5, and
// lists of values up to 6 on headers of 200 bytes.
const freeSteps = 3 << 30

// The steps an evaluation takes whatever its patterns match, by what they are
// taken for: a statement, a principal it names, a judgement of a condition, one
// of the condition's values, a variable in one and a key of the request that a
// variable may name.
const (
	statementSteps = 16
	principalSteps = 4
	conditionSteps = 64
	valueSteps     = 2
	variableSteps  = 16
	keySteps       = 16
)

// amazonConversions is how often amazonTyped converts the request's value.
const amazonConversions = 4

// drawnSteps is how many steps an evaluation draws ahead, so that the
// evaluations of a request that run at once seldom meet.
const drawnSteps = 1 << 10

// owedSteps is how many steps a matcher's tries take before it spends them, so
// that evaluations that run at once go little past what their request has left.
const owedSteps = 1 << 16

// Budget is how much the matching of one request's policies may still cost.
// Every evaluation for the request shares it (Env.SetBudget).
//
// A pattern can cost its length for each byte of the value it is matched with,
// and a policy can hold many, so that a request without credentials could load
// the gateway for minutes. An evaluation that would cost more than what is left
// refuses instead, whatever the policy says: Policy.Eval is Deny.
type Budget struct {
	left  atomic.Int64
	free  atomic.Int64
	state atomic.Int32
}

// The states of a Budget.
const (
	budgetHolds int32 = iota
	// budgetRefused is that an evaluation was refused, and budgetReported that
	// Refused has said so.
	budgetRefused
	budgetReported
)

// NewBudget returns the Budget of one request.
func NewBudget() *Budget { return newBudget(requestSteps) }

func newBudget(steps int64) *Budget {
	b := new(Budget)
	b.left.Store(steps)
	b.free.Store(freeSteps)
	return b
}

// Refused is whether an evaluation cost too much, and true only once, so that a
// request of many such evaluations is logged once.
func (b *Budget) Refused() bool { return b.state.CompareAndSwap(budgetRefused, budgetReported) }

// meter counts the steps of one evaluation. A nil one, or one of no budget,
// counts nothing and refuses nothing.
type meter struct {
	budget *Budget
	// steps are left to take before more are drawn from budget, and drew is
	// whether any were.
	steps int
	drew  bool
	// over is whether the evaluation needed more than budget held. What its
	// matches answer from then on means nothing, and Statement.eval refuses.
	over bool
}

// open gives the evaluation of a policy of size bytes its own steps, and close
// gives back what it did not take.
func (m *meter) open(size int) {
	if !m.limited() {
		return
	}
	own := int64(ownSteps * size)
	if left := m.budget.free.Add(-own); left < 0 {
		short := min(-left, own)
		m.budget.free.Add(short)
		own -= short
	}
	m.steps = int(own)
}

func (m *meter) close() {
	if m.limited() && !m.drew {
		m.budget.free.Add(int64(m.steps))
	}
}

func (m *meter) limited() bool { return m != nil && m.budget != nil }

func (m *meter) spend(steps int) {
	if !m.limited() {
		return
	}
	if m.steps -= steps; m.steps < 0 {
		m.drew = true
		if m.budget.left.Add(int64(m.steps-drawnSteps)) < 0 {
			m.refuse()
		}
		m.steps = drawnSteps
	}
}

func (m *meter) refuse() {
	m.over = true
	m.budget.state.CompareAndSwap(budgetHolds, budgetRefused)
}

// left is how many steps the evaluation may still take.
func (m *meter) left() int {
	if !m.limited() {
		return math.MaxInt
	}
	return m.steps + int(max(m.budget.left.Load(), 0))
}

// affords is whether the evaluation may take as many steps as something costs
// that nothing stops once it runs. It spends them, or refuses the evaluation and
// leaves what is left to the request's others.
func (m *meter) affords(steps int) bool {
	if !m.limited() {
		return true
	}
	if m.over {
		return false
	}
	draw := int64(max(steps-m.steps, 0))
	for draw > 0 {
		left := m.budget.left.Load()
		if draw > left {
			m.refuse()
			return false
		}
		if m.budget.left.CompareAndSwap(left, left-draw) {
			break
		}
	}
	m.steps = max(m.steps-steps, 0)
	return true
}

// tries is how many steps the tries of a segment may take, up to steps, before a
// pass of about pass steps takes over from them. They leave it what it costs, and
// over, what they may take past the answer, unless the pass is too much anyway.
func (m *meter) tries(steps, pass, over int) int {
	left := m.left()
	if pass += pass / 16; pass <= left {
		left = max(left-pass-over, 0)
	}
	return min(steps, left)
}

// refuses is whether the evaluation has cost too much.
func (m *meter) refuses() bool { return m != nil && m.over }

// byteSearchSteps is what it costs to look for a byte in n others.
func byteSearchSteps(n int) int { return n / 128 }

// searchSteps is what strings.Index costs over n bytes that hold many starts of
// a string of size bytes.
func searchSteps(n, size int) int { return n * min(size, 32) / 128 }

// scanSteps is what it costs to look once at each byte of a value of n, several
// at a time, for what a condition asks of it.
func scanSteps(n int) int { return 4 + n/16 }

// convertSteps is what it costs to read n bytes as a number, a date or another
// type.
func convertSteps(n int) int { return 128 + n }

// pairSteps is what it costs to give a matcher a value of n bytes, whatever
// the pattern.
func pairSteps(n int) int { return 4 + byteSearchSteps(n) }
