package ir

// Ty is the machine type of a value in flight. Aggregates are absent on purpose:
// they live in memory and are referenced by a Ptr.
type Ty int

const (
	TyI8 Ty = iota
	TyU8
	TyI16
	TyU16
	TyI32
	TyU32
	TyI64
	TyU64
	TyF64
	// TyPtr is a pointer; 8 bytes, integer-class in the ABI.
	TyPtr
)

// Size is the type's size in bytes.
func (t Ty) Size() uint32 {
	switch t {
	case TyI8, TyU8:
		return 1
	case TyI16, TyU16:
		return 2
	case TyI32, TyU32:
		return 4
	default: // I64, U64, F64, Ptr
		return 8
	}
}

// IsFloat reports whether this is the floating-point class (vs integer/pointer).
func (t Ty) IsFloat() bool { return t == TyF64 }

// IsSigned reports whether an integer type is signed. F64/Ptr report false.
func (t Ty) IsSigned() bool {
	switch t {
	case TyI8, TyI16, TyI32, TyI64:
		return true
	default:
		return false
	}
}

// Vreg is a virtual register: a single-assignment typed temporary, numbered per
// function.
type Vreg = uint32

// BlockId is a basic-block id, an index into Func.Blocks.
type BlockId = uint32

// SlotId is a frame-slot (alloca) id, an index into Func.Slots.
type SlotId = uint32

// StrId is an interned string-literal id, an index into Program.Strings.
type StrId = uint32

// GlobalId is a global id, an index into Program.Globals.
type GlobalId = uint32

// ValKind tags a Val operand.
type ValKind int

const (
	ValReg    ValKind = iota // an SSA register (Reg)
	ValImmInt                // an integer immediate (Int)
	ValImmF64                // an F64 immediate, as raw bits (Bits)
)

// Val is an operand: an SSA register or an immediate. Immediates let constant
// folding in lowering flow straight through to the backends. F64 immediates are
// stored as raw bits so equality is bitwise (NaNs compare by bit pattern).
type Val struct {
	Kind ValKind
	Reg  Vreg
	Int  int64
	Bits uint64
}

// RegVal builds a register operand.
func RegVal(v Vreg) Val { return Val{Kind: ValReg, Reg: v} }

// ImmIntVal builds an integer-immediate operand.
func ImmIntVal(n int64) Val { return Val{Kind: ValImmInt, Int: n} }

// ImmF64Val builds an F64-immediate operand from its raw bits.
func ImmF64Val(bits uint64) Val { return Val{Kind: ValImmF64, Bits: bits} }

// AsReg returns the register this operand reads, if any (for liveness/verification).
func (v Val) AsReg() (Vreg, bool) {
	if v.Kind == ValReg {
		return v.Reg, true
	}
	return 0, false
}
