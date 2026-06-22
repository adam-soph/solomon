// IR-level scalar simplification — an IR→IR optimization pass run by Lower (after
// lowering, before later loop optimization). Every rewrite is behavior-preserving,
// so the interpreter and the native backends, which consume the same optimized IR, agree.
//
// Every rewrite is behavior-preserving against that oracle:
//   - Constant folding evaluates a Bin/Cmp whose operands are both immediates
//     through the SAME functions the oracle runs (EvalBin/EvalCmp), so the folded
//     constant is bit-identical — including i64::MIN/-1 wrap, unsigned divide, and
//     the truncated float Mod. Integer divide/modulo by zero is left unfolded so the
//     runtime trap still happens exactly where the oracle's does.
//   - Algebraic identities (x+0, x*1, x&-1, …) are value-preserving at the full
//     64-bit width EvalBin computes at. Integer ops only — x+0.0 is not identity for -0.0.
//   - Power-of-2 strength reduction rewrites Mul/Div/Mod by a constant power of two
//     into shifts/masks that reproduce wrapping_* exactly.
//
// Sub-word truncation is never this pass's concern: the IR computes integer Bin at
// full 64 bits and lowering already inserts an explicit Cast for any narrowing.
//
// The arithmetic core (RVal/EvalBin/EvalCmp) is hosted here: it is the single
// source of truth for IR-op semantics, shared by the interpreter, the backends,
// and this constant folder.

package ir

import (
	"errors"
	"math"
	"math/bits"
)

// Simplify runs scalar simplification over every function in p — constant folding /
// identities / strength reduction, then trivial-phi elimination (which the folding
// can expose and which unblocks later loop-invariant code motion). It mutates p in
// place.
func Simplify(p *Program) {
	for i := range p.Funcs {
		f := &p.Funcs[i]
		runFunc(f)
		eliminateTrivialPhis(f)
	}
}

// eliminateTrivialPhis removes trivial phi nodes — those whose arguments are,
// ignoring self-references, all a single value V. Such a phi always equals V, so
// every use of it is replaced by V and the phi deleted. This collapses the
// loop-invariant header phis SSA construction inserts for a value merely live
// across a loop, so LICM can treat it as invariant.
func eliminateTrivialPhis(f *Func) {
	for {
		foundBi, foundPi := -1, -1
		var foundDst Vreg
		var foundVal Val
	scan:
		for bi := range f.Blocks {
			b := &f.Blocks[bi]
			for pi := range b.Phis {
				phi := &b.Phis[pi]
				var only Val
				haveOnly := false
				trivial := true
				for _, a := range phi.Args {
					if a.Val == RegVal(phi.Dst) {
						continue // self-reference: contributes nothing
					}
					switch {
					case !haveOnly:
						only, haveOnly = a.Val, true
					case only == a.Val:
						// same value: still trivial
					default:
						trivial = false
					}
					if !trivial {
						break
					}
				}
				if trivial && haveOnly {
					foundBi, foundPi, foundDst, foundVal = bi, pi, phi.Dst, only
					break scan
				}
				// All args self-referential — an undefined/dead phi; leave it.
			}
		}
		if foundBi < 0 {
			break
		}
		b := &f.Blocks[foundBi]
		b.Phis = append(b.Phis[:foundPi], b.Phis[foundPi+1:]...)
		replaceAllUses(f, foundDst, foundVal)
	}
}

// replaceAllUses replaces every operand use of Reg(from) (in phis, instructions,
// and terminators) with to.
func replaceAllUses(f *Func, from Vreg, to Val) {
	target := RegVal(from)
	for bi := range f.Blocks {
		b := &f.Blocks[bi]
		for pi := range b.Phis {
			for ai := range b.Phis[pi].Args {
				if b.Phis[pi].Args[ai].Val == target {
					b.Phis[pi].Args[ai].Val = to
				}
			}
		}
		for _, inst := range b.Insts {
			InstForEachUseMut(inst, func(v *Val) {
				if *v == target {
					*v = to
				}
			})
		}
		TermForEachUseMut(b.Term, func(v *Val) {
			if *v == target {
				*v = to
			}
		})
	}
}

func runFunc(f *Func) {
	for bi := range f.Blocks {
		b := &f.Blocks[bi]
		out := make([]Inst, 0, len(b.Insts))
		for _, inst := range b.Insts {
			simplifyInst(inst, &out)
		}
		b.Insts = out
	}
}

// simplifyInst appends the simplified form of inst to out. Every rewrite is a
// single replacement instruction, so SSA and the vreg count are preserved. The
// default is to push inst unchanged.
func simplifyInst(inst Inst, out *[]Inst) {
	switch v := inst.(type) {
	case *Bin:
		// 1. Constant fold (both operands immediate) — via the oracle's arithmetic.
		if l, ok := asRVal(v.Lhs); ok {
			if r, ok := asRVal(v.Rhs); ok {
				if folded, err := EvalBin(v.Op, v.Ty, v.Signed, l, r); err == nil {
					*out = append(*out, &Mov{Dst: v.Dst, Ty: v.Ty, Src: fromRVal(folded, v.Ty)})
					return
				}
				// Folding failed (integer div/mod by zero): keep the op so the trap survives.
			}
		}
		// 2/3. Identities + power-of-2 strength reduction (integer ops only).
		if !v.Ty.IsFloat() && tryIntRewrite(v.Dst, v.Op, v.Ty, v.Signed, v.Lhs, v.Rhs, out) {
			return
		}
		*out = append(*out, inst)
	case *Cmp:
		if l, ok := asRVal(v.Lhs); ok {
			if r, ok := asRVal(v.Rhs); ok {
				n := int64(0)
				if EvalCmp(v.Op, v.Ty, v.Signed, l, r) {
					n = 1
				}
				*out = append(*out, &Mov{Dst: v.Dst, Ty: v.Ty, Src: ImmIntVal(n)})
				return
			}
		}
		*out = append(*out, inst)
	default:
		*out = append(*out, inst)
	}
}

// tryIntRewrite rewrites an integer Bin via an algebraic identity or power-of-2
// strength reduction, appending the replacement(s) to out. Returns true if it
// handled the instruction.
func tryIntRewrite(dst Vreg, op BinOp, ty Ty, signed bool, lhs, rhs Val, out *[]Inst) bool {
	zero := ImmIntVal(0)
	mov := func(src Val) { *out = append(*out, &Mov{Dst: dst, Ty: ty, Src: src}) }
	shl := func(x Val, k int64) {
		*out = append(*out, &Bin{Dst: dst, Op: BinShl, Ty: ty, Signed: signed, Lhs: x, Rhs: ImmIntVal(k)})
	}
	switch op {
	case BinAdd, BinBitOr, BinBitXor:
		// x op 0 → x ; 0 op x → x (commutative, identity element 0).
		if rhs == zero {
			mov(lhs)
			return true
		}
		if lhs == zero {
			mov(rhs)
			return true
		}
	case BinSub:
		// x - 0 → x (not commutative).
		if rhs == zero {
			mov(lhs)
			return true
		}
	case BinShl, BinShr:
		// x << 0 → x ; x >> 0 → x.
		if rhs == zero {
			mov(lhs)
			return true
		}
	case BinBitAnd:
		if rhs == ImmIntVal(-1) {
			mov(lhs)
			return true
		}
		if lhs == ImmIntVal(-1) {
			mov(rhs)
			return true
		}
		if rhs == zero || lhs == zero {
			mov(zero)
			return true
		}
	case BinMul:
		if rhs == ImmIntVal(1) {
			mov(lhs)
			return true
		}
		if lhs == ImmIntVal(1) {
			mov(rhs)
			return true
		}
		if rhs == zero || lhs == zero {
			mov(zero)
			return true
		}
		// x * 2^k → x << k (low 64 bits of the product equal the shift).
		if rhs.Kind == ValImmInt {
			if k, ok := pow2(rhs.Int); ok {
				shl(lhs, k)
				return true
			}
		}
		if lhs.Kind == ValImmInt {
			if k, ok := pow2(lhs.Int); ok {
				shl(rhs, k)
				return true
			}
		}
	case BinDiv:
		if rhs == ImmIntVal(1) {
			mov(lhs)
			return true
		}
		if rhs.Kind == ValImmInt {
			if k, ok := pow2(rhs.Int); ok && !signed {
				// unsigned x / 2^k → x u>> k (a single shift).
				*out = append(*out, &Bin{Dst: dst, Op: BinShr, Ty: ty, Signed: false, Lhs: lhs, Rhs: ImmIntVal(k)})
				return true
			}
			// Signed divide by a power of two is left to the hardware divider: its
			// round-toward-zero bias sequence costs more under spill-everything than
			// one sdiv/idiv. (A spill-free expansion belongs in each backend's isel.)
		}
	case BinMod:
		if rhs.Kind == ValImmInt {
			if _, ok := pow2(rhs.Int); ok && !signed {
				// unsigned x % 2^k → x & (2^k - 1).
				*out = append(*out, &Bin{Dst: dst, Op: BinBitAnd, Ty: ty, Signed: false, Lhs: lhs, Rhs: ImmIntVal(rhs.Int - 1)})
				return true
			}
			// Signed modulo by a power of two is deferred; fall through to full Mod.
		}
	}
	return false
}

// pow2 returns k if c is a power of two 2^k with k in 1..=62. Excludes 1 (2^0, an
// identity handled separately) and 2^63 (negative as int64).
func pow2(c int64) (int64, bool) {
	if c >= 2 && bits.OnesCount64(uint64(c)) == 1 {
		k := int64(bits.TrailingZeros64(uint64(c)))
		if k >= 1 && k <= 62 {
			return k, true
		}
	}
	return 0, false
}

// asRVal reads an immediate operand as an RVal for folding; false for a register.
func asRVal(v Val) (RVal, bool) {
	switch v.Kind {
	case ValImmInt:
		return IntRVal(v.Int), true
	case ValImmF64:
		return FloatRVal(math.Float64frombits(v.Bits)), true
	default: // ValReg
		return RVal{}, false
	}
}

// fromRVal converts a folded RVal back to an immediate Val of the op's result type.
func fromRVal(v RVal, ty Ty) Val {
	if v.isFloat {
		return ImmF64Val(math.Float64bits(v.f))
	}
	if ty.IsFloat() {
		return ImmF64Val(math.Float64bits(float64(v.i)))
	}
	return ImmIntVal(v.i)
}

// ---- IR-op arithmetic ----

// RVal is a runtime scalar value for constant folding: an integer or a float. It is
// the value domain of EvalBin/EvalCmp — the single source of truth for IR-op
// semantics, shared with the (future) interpreter so folded constants match exactly.
type RVal struct {
	isFloat bool
	i       int64
	f       float64
}

// IntRVal builds an integer RVal.
func IntRVal(i int64) RVal { return RVal{i: i} }

// FloatRVal builds a floating-point RVal.
func FloatRVal(f float64) RVal { return RVal{isFloat: true, f: f} }

func (v RVal) asI64() int64 {
	if v.isFloat {
		return int64(v.f)
	}
	return v.i
}

func (v RVal) asF64() float64 {
	if v.isFloat {
		return v.f
	}
	return float64(v.i)
}

// IsFloat reports whether this runtime value is a float (vs an integer). Exported so
// the interpreter (in package hcc) can read values produced by EvalBin/EvalCmp without
// reimplementing IR-op arithmetic — the folder and the oracle stay one source of truth.
func (v RVal) IsFloat() bool { return v.isFloat }

// AsI64 reads the value as a 64-bit integer (truncating a float toward zero).
func (v RVal) AsI64() int64 { return v.asI64() }

// AsF64 reads the value as a float (converting an integer).
func (v RVal) AsF64() float64 { return v.asF64() }

// EvalBin evaluates a binary op at the frozen ty/signedness the IR Bin carries,
// matching the interpreter exactly: 64-bit wrapping integer arithmetic, signed vs
// unsigned divide/shift, and the truncated float Mod (HolyC's Fmod form). Integer
// divide/modulo by zero, and a bitwise op on a float, return an error (left unfolded).
func EvalBin(op BinOp, ty Ty, signed bool, l, r RVal) (RVal, error) {
	if ty.IsFloat() {
		a, b := l.asF64(), r.asF64()
		var v float64
		switch op {
		case BinAdd:
			v = a + b
		case BinSub:
			v = a - b
		case BinMul:
			v = a * b
		case BinDiv:
			v = a / b
		case BinMod:
			// Truncated remainder a - trunc(a/b)*b (HolyC Fmod), not Go's a%b.
			v = a - math.Trunc(a/b)*b
		case BinPow:
			v = math.Pow(a, b) // HolyC `` ` `` exponentiation
		default:
			return RVal{}, errors.New("bitwise op on a float")
		}
		return FloatRVal(v), nil
	}
	a, b := l.asI64(), r.asI64()
	var v int64
	switch op {
	case BinAdd:
		v = a + b
	case BinSub:
		v = a - b
	case BinMul:
		v = a * b
	case BinDiv:
		if b == 0 {
			return RVal{}, errors.New("division by zero")
		}
		if signed {
			v = a / b // Go defines MinInt64/-1 == MinInt64 (wraps), matching wrapping_div.
		} else {
			v = int64(uint64(a) / uint64(b))
		}
	case BinMod:
		if b == 0 {
			return RVal{}, errors.New("division by zero")
		}
		if signed {
			v = a % b
		} else {
			v = int64(uint64(a) % uint64(b))
		}
	case BinBitAnd:
		v = a & b
	case BinBitOr:
		v = a | b
	case BinBitXor:
		v = a ^ b
	case BinShl:
		v = a << (uint(uint32(b)) % 64) // wrapping_shl(b as u32)
	case BinShr:
		sh := uint(uint32(b)) % 64 // wrapping_shr(b as u32)
		if signed {
			v = a >> sh // arithmetic shift
		} else {
			v = int64(uint64(a) >> sh) // logical shift
		}
	default:
		return RVal{}, errors.New("unknown binop")
	}
	return IntRVal(v), nil
}

// EvalCmp evaluates a comparison at the frozen signed/ty the IR Cmp carries (full
// 64-bit integer compares, not via f64); the relational signedness was decided once
// at lowering.
func EvalCmp(op CmpOp, ty Ty, signed bool, l, r RVal) bool {
	if ty.IsFloat() {
		a, b := l.asF64(), r.asF64()
		switch op {
		case CmpEq:
			return a == b
		case CmpNe:
			return a != b
		case CmpLt:
			return a < b
		case CmpLe:
			return a <= b
		case CmpGt:
			return a > b
		default: // CmpGe
			return a >= b
		}
	}
	a, b := l.asI64(), r.asI64()
	switch op {
	case CmpEq:
		return a == b
	case CmpNe:
		return a != b
	}
	if signed {
		switch op {
		case CmpLt:
			return a < b
		case CmpLe:
			return a <= b
		case CmpGt:
			return a > b
		default: // CmpGe
			return a >= b
		}
	}
	ua, ub := uint64(a), uint64(b)
	switch op {
	case CmpLt:
		return ua < ub
	case CmpLe:
		return ua <= ub
	case CmpGt:
		return ua > ub
	default: // CmpGe
		return ua >= ub
	}
}
