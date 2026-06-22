package ir

// Inst is a three-address instruction. Each defines at most one Vreg (Dst). The
// concrete variants are the pointer structs below; inspect one with a type switch.
type Inst any

// Bin is `dst = lhs <op> rhs`, computed at width Ty (the promoted width); Signed
// selects arithmetic-vs-logical shift and signed-vs-unsigned divide/mod.
type Bin struct {
	Dst    Vreg
	Op     BinOp
	Ty     Ty
	Signed bool
	Lhs    Val
	Rhs    Val
}

// Un is `dst = <op> src` at width Ty.
type Un struct {
	Dst Vreg
	Op  UnOp
	Ty  Ty
	Src Val
}

// Cast is `dst = (src as To)`. Fully determined by (From, To): integer
// truncate/sign-extend/zero-extend, float<->int conversion, and bool normalisation.
type Cast struct {
	Dst  Vreg
	To   Ty
	From Ty
	Src  Val
}

// Cmp is `dst = (lhs <op> rhs) ? 1 : 0`, at width Ty. The value form of a
// comparison (the branch form lives in Cond with Kind==CondCmp).
type Cmp struct {
	Dst    Vreg
	Op     CmpOp
	Ty     Ty
	Signed bool
	Lhs    Val
	Rhs    Val
}

// Mov is `dst = src` — a register copy. Not produced by lowering (SSA form has
// none); the backend's out-of-SSA pass emits these to resolve phi nodes, so a Dst
// may be assigned by several Movs across predecessors.
type Mov struct {
	Dst Vreg
	Ty  Ty
	Src Val
}

// SlotAddr is `dst = &slot + off`.
type SlotAddr struct {
	Dst  Vreg
	Slot SlotId
	Off  uint32
}

// GlobalAddr is `dst = &global + off`.
type GlobalAddr struct {
	Dst    Vreg
	Global GlobalId
	Off    uint32
}

// StrAddr is `dst = &string[Str]` (the literal's stable address).
type StrAddr struct {
	Dst Vreg
	Str StrId
}

// FuncAddr is `dst = &func` (a self-resolved function address).
type FuncAddr struct {
	Dst  Vreg
	Func string
}

// PtrAdd is `dst = base + index * stride` (array/pointer indexing, gep-like).
type PtrAdd struct {
	Dst    Vreg
	Base   Val
	Index  Val
	Stride uint32
}

// Load is `dst = *(ty *)addr`, sign/zero-extending the loaded Ty to 64 bits.
type Load struct {
	Dst  Vreg
	Ty   Ty
	Addr Val
}

// Store is `*(ty *)addr = val`, truncating Val to Ty.
type Store struct {
	Ty   Ty
	Addr Val
	Val  Val
}

// MemCpy is `memcpy(dst, src, len)` — a by-value class/array copy.
type MemCpy struct {
	Dst Val
	Src Val
	Len uint32
}

// MemZero is `memset(dst, 0, len)` — zero a slot before a partial initializer.
type MemZero struct {
	Dst Val
	Len uint32
}

// Call is a call to an ordinary function (direct or through a pointer). Aggregate
// returns go through Sret. Dst is nil for a void call; Sret is nil unless the
// return is an aggregate.
type Call struct {
	Dst     *Vreg
	Ret     Ret
	Callee  Callee
	Args    []ArgVal
	Sret    *Val
	Varargs VarargInfo
}

// PrimInst is a primitive intrinsic the backends/interpreter lower specially. Width
// carries the pointee width for width-directed atomics. Dst/Width are nil when absent.
type PrimInst struct {
	Dst   *Vreg
	Prim  Prim
	Args  []Val
	Width *Ty
}

// TryBegin opens an exception region: push an ExcFrame (stored in Frame) whose
// landing pad is block Pad. A throw in this region transfers to Pad.
type TryBegin struct {
	Pad   BlockId
	Frame SlotId
}

// TryEnd closes the most recent exception region on normal completion.
type TryEnd struct{}

// CalleeKind tags the target of a Call.
type CalleeKind int

const (
	CalleeDirect CalleeKind = iota
	CalleeIndirect
)

// Callee is the target of a Call: a direct name or an indirect operand.
type Callee struct {
	Kind CalleeKind
	Name string // valid when Kind==CalleeDirect
	Val  Val    // valid when Kind==CalleeIndirect
}

// DirectCallee builds a direct (named) call target.
func DirectCallee(name string) Callee { return Callee{Kind: CalleeDirect, Name: name} }

// IndirectCallee builds an indirect (through-a-pointer) call target.
func IndirectCallee(v Val) Callee { return Callee{Kind: CalleeIndirect, Val: v} }

// ArgVal is one call argument: its ABI class plus the operand carrying it.
type ArgVal struct {
	Ty  ArgTy
	Val Val
}

// VarargBuf is the packed variadic argument buffer: a slot plus a byte offset.
type VarargBuf struct {
	Slot SlotId
	Off  uint32
}

// VarargInfo is the hidden variadic state placed alongside a call to a `...`
// function. Buf is the packed argument buffer (nil if none) and Count the number
// of trailing variadic args. The zero value is the non-variadic default.
type VarargInfo struct {
	IsVarargs bool
	Buf       *VarargBuf
	Count     uint32
}

// ---- instruction queries ----

// InstDef is the vreg an instruction defines (its SSA result), or false for
// instructions that write only memory (Store/MemCpy/MemZero) or nothing
// (TryBegin/TryEnd), and for a void Call/PrimInst.
func InstDef(i Inst) (Vreg, bool) {
	switch i := i.(type) {
	case *Bin:
		return i.Dst, true
	case *Un:
		return i.Dst, true
	case *Cast:
		return i.Dst, true
	case *Cmp:
		return i.Dst, true
	case *Mov:
		return i.Dst, true
	case *SlotAddr:
		return i.Dst, true
	case *GlobalAddr:
		return i.Dst, true
	case *StrAddr:
		return i.Dst, true
	case *FuncAddr:
		return i.Dst, true
	case *PtrAdd:
		return i.Dst, true
	case *Load:
		return i.Dst, true
	case *Call:
		if i.Dst != nil {
			return *i.Dst, true
		}
		return 0, false
	case *PrimInst:
		if i.Dst != nil {
			return *i.Dst, true
		}
		return 0, false
	default: // Store, MemCpy, MemZero, TryBegin, TryEnd
		return 0, false
	}
}

// InstDefMut is a pointer to the Vreg an instruction defines, or nil for an
// effect-only instruction. The mirror of InstDef, for vreg renumbering.
func InstDefMut(i Inst) *Vreg {
	switch i := i.(type) {
	case *Bin:
		return &i.Dst
	case *Un:
		return &i.Dst
	case *Cast:
		return &i.Dst
	case *Cmp:
		return &i.Dst
	case *Mov:
		return &i.Dst
	case *SlotAddr:
		return &i.Dst
	case *GlobalAddr:
		return &i.Dst
	case *StrAddr:
		return &i.Dst
	case *FuncAddr:
		return &i.Dst
	case *PtrAdd:
		return &i.Dst
	case *Load:
		return &i.Dst
	case *Call:
		return i.Dst // *Vreg, may be nil
	case *PrimInst:
		return i.Dst
	default:
		return nil
	}
}

// InstForEachUse visits each Val operand an instruction reads, including an indirect
// call's callee. Non-operand references (slot/global/string ids) are not visited;
// Verify range-checks those separately.
func InstForEachUse(i Inst, f func(Val)) {
	switch i := i.(type) {
	case *Bin:
		f(i.Lhs)
		f(i.Rhs)
	case *Cmp:
		f(i.Lhs)
		f(i.Rhs)
	case *Un:
		f(i.Src)
	case *Cast:
		f(i.Src)
	case *Mov:
		f(i.Src)
	case *PtrAdd:
		f(i.Base)
		f(i.Index)
	case *Load:
		f(i.Addr)
	case *Store:
		f(i.Addr)
		f(i.Val)
	case *MemCpy:
		f(i.Dst)
		f(i.Src)
	case *MemZero:
		f(i.Dst)
	case *Call:
		if i.Callee.Kind == CalleeIndirect {
			f(i.Callee.Val)
		}
		for _, a := range i.Args {
			f(a.Val)
		}
		if i.Sret != nil {
			f(*i.Sret)
		}
	case *PrimInst:
		for _, a := range i.Args {
			f(a)
		}
	}
}

// InstForEachUseMut is the mutable mirror of InstForEachUse, for operand rewrites.
// It visits exactly the same operands.
func InstForEachUseMut(i Inst, f func(*Val)) {
	switch i := i.(type) {
	case *Bin:
		f(&i.Lhs)
		f(&i.Rhs)
	case *Cmp:
		f(&i.Lhs)
		f(&i.Rhs)
	case *Un:
		f(&i.Src)
	case *Cast:
		f(&i.Src)
	case *Mov:
		f(&i.Src)
	case *PtrAdd:
		f(&i.Base)
		f(&i.Index)
	case *Load:
		f(&i.Addr)
	case *Store:
		f(&i.Addr)
		f(&i.Val)
	case *MemCpy:
		f(&i.Dst)
		f(&i.Src)
	case *MemZero:
		f(&i.Dst)
	case *Call:
		if i.Callee.Kind == CalleeIndirect {
			f(&i.Callee.Val)
		}
		for ai := range i.Args {
			f(&i.Args[ai].Val)
		}
		if i.Sret != nil {
			f(i.Sret)
		}
	case *PrimInst:
		for ai := range i.Args {
			f(&i.Args[ai])
		}
	}
}
