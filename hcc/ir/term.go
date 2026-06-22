package ir

// Term is a block terminator. The concrete variants are the pointer structs below.
type Term any

// Br is an unconditional branch.
type Br struct{ Target BlockId }

// CondBr branches to T if Cond holds, else F.
type CondBr struct {
	Cond Cond
	T    BlockId
	F    BlockId
}

// SwitchCase is one inclusive range case `[Lo, Hi]` of a Switch.
type SwitchCase struct {
	Lo    int64
	Hi    int64
	Block BlockId
}

// Switch is a multi-way branch. A dense, all-constant switch is eligible for an
// O(1) jump table.
type Switch struct {
	Val     Val
	Ty      Ty
	Signed  bool
	Cases   []SwitchCase
	Default BlockId
}

// RetTerm returns a scalar value, or nil for void / sret-aggregate returns.
type RetTerm struct{ Val *Val }

// Throw is `throw val;` (the value already coerced to I64).
type Throw struct{ Val Val }

// Rethrow is a bare `throw;` — re-raise the current Fs->except_ch.
type Rethrow struct{}

// Unreachable marks control that cannot reach here (e.g. after a tail Exit).
type Unreachable struct{}

// CondKind tags a branch condition.
type CondKind int

const (
	CondNonZero CondKind = iota // branch on Val != 0 at width Ty
	CondCmp                     // branch on a comparison, avoiding a materialised 0/1
)

// Cond is a branch condition.
type Cond struct {
	Kind   CondKind
	Val    Val // valid when Kind==CondNonZero
	Ty     Ty
	Op     CmpOp // valid when Kind==CondCmp
	Signed bool
	Lhs    Val
	Rhs    Val
}

// NonZeroCond builds a "branch on val != 0" condition.
func NonZeroCond(val Val, ty Ty) Cond { return Cond{Kind: CondNonZero, Val: val, Ty: ty} }

// CmpCond builds a "branch on comparison" condition.
func CmpCond(op CmpOp, ty Ty, signed bool, lhs, rhs Val) Cond {
	return Cond{Kind: CondCmp, Op: op, Ty: ty, Signed: signed, Lhs: lhs, Rhs: rhs}
}

// ---- terminator queries ----

// TermSuccessors is the block ids a terminator may transfer to.
func TermSuccessors(t Term) []BlockId {
	switch t := t.(type) {
	case *Br:
		return []BlockId{t.Target}
	case *CondBr:
		return []BlockId{t.T, t.F}
	case *Switch:
		s := make([]BlockId, 0, len(t.Cases)+1)
		for _, c := range t.Cases {
			s = append(s, c.Block)
		}
		return append(s, t.Default)
	default: // RetTerm, Throw, Rethrow, Unreachable
		return nil
	}
}

// TermForEachUse visits each Val operand a terminator reads (branch targets are not
// operands; see TermSuccessors). Shared by liveness and the verifier so they agree.
func TermForEachUse(t Term, f func(Val)) {
	switch t := t.(type) {
	case *CondBr:
		switch t.Cond.Kind {
		case CondNonZero:
			f(t.Cond.Val)
		case CondCmp:
			f(t.Cond.Lhs)
			f(t.Cond.Rhs)
		}
	case *Switch:
		f(t.Val)
	case *RetTerm:
		if t.Val != nil {
			f(*t.Val)
		}
	case *Throw:
		f(t.Val)
	}
}

// TermForEachUseMut is the mutable mirror of TermForEachUse, for operand rewrites.
func TermForEachUseMut(t Term, f func(*Val)) {
	switch t := t.(type) {
	case *CondBr:
		switch t.Cond.Kind {
		case CondNonZero:
			f(&t.Cond.Val)
		case CondCmp:
			f(&t.Cond.Lhs)
			f(&t.Cond.Rhs)
		}
	case *Switch:
		f(&t.Val)
	case *RetTerm:
		if t.Val != nil {
			f(t.Val)
		}
	case *Throw:
		f(&t.Val)
	}
}
