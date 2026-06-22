// Package ir is a low-level, SSA-form intermediate representation for hcc.
//
// Lowering turns the typed, laid-out AST into this IR; the interpreter executes
// it and the backends select instructions from it. Because the consumers read one
// IR, they agree by construction.
//
// Shape: register-based three-address code in full SSA form (typed virtual
// registers, phi at control-flow joins), organised as basic blocks per function.
// It is "near machine code": memory is explicit (Load/Store with a width),
// addressing is explicit (SlotAddr/PtrAdd), and every arithmetic op carries its
// width and signedness. The HolyC promotion/signedness/coercion rules are decided
// once during lowering and frozen into the ops, so no consumer re-derives them.
//
// A scalar local whose address is never taken becomes an SSA value (a Vreg);
// everything addressable — aggregates, address-taken locals, globals, the heap —
// lives in memory reached through typed loads and stores. Aggregates therefore
// never have a Ty; they are referenced by their address.
//
// Sum types with payloads are represented as tagged structs when small and
// value-semantic (Val, Ret, ArgTy, Callee, Cond, Prim) or as `any` plus concrete
// structs when large and polymorphic (Inst, Term). The
// definitions are split across files by concept: ty.go (machine types, ids,
// operands), op.go (operators), inst.go (instructions), term.go (terminators),
// prim.go (intrinsics), program.go (module/function structure), verify.go (the
// structural checker).
package ir

import "github.com/adam-soph/solomon/hcc/ast"

// ENTRY is the synthetic name of the top-level-code entry function: the IR
// function that holds a program's top-level statements. Lowering emits it and
// the interpreter/backends look it up by this name.
const ENTRY = "@entry"

// Program is a whole program after lowering.
type Program struct {
	Funcs   []Func
	Globals []Global
	// Strings are interned, NUL-terminated string-literal bytes. StrAddr targets
	// these; each literal has one stable address.
	Strings [][]byte
	// Layouts is the one shared repr(C) layout table, so the interpreter and
	// backends size and offset aggregates identically.
	Layouts *ast.Layouts
}

// RetKind tags how a function returns its result.
type RetKind int

const (
	RetVoid RetKind = iota
	RetScalar
	RetAgg // returned by value through a caller-provided sret pointer
)

// Ret is how a function returns its result.
type Ret struct {
	Kind  RetKind
	Ty    Ty     // valid when Kind==RetScalar
	Size  uint32 // valid when Kind==RetAgg
	Align uint32
}

// VoidRet builds a void return.
func VoidRet() Ret { return Ret{Kind: RetVoid} }

// ScalarRet builds a scalar return of the given type.
func ScalarRet(t Ty) Ret { return Ret{Kind: RetScalar, Ty: t} }

// AggRet builds an aggregate (sret) return.
func AggRet(size, align uint32) Ret { return Ret{Kind: RetAgg, Size: size, Align: align} }

// ArgTyKind tags how an argument or parameter is passed.
type ArgTyKind int

const (
	ArgTyInt     ArgTyKind = iota // an integer/pointer-class scalar of width Ty
	ArgTyFloat                    // a float-class scalar (F64)
	ArgTyAggAddr                  // a by-value aggregate, carried by address; the callee copies it
)

// ArgTy is how an argument or parameter is passed, per the internal ABI.
type ArgTy struct {
	Kind  ArgTyKind
	Ty    Ty     // valid when Kind==ArgTyInt
	Size  uint32 // valid when Kind==ArgTyAggAddr
	Align uint32
}

// IntArg builds an integer/pointer-class argument class.
func IntArg(t Ty) ArgTy { return ArgTy{Kind: ArgTyInt, Ty: t} }

// FloatArg builds a float-class argument class.
func FloatArg() ArgTy { return ArgTy{Kind: ArgTyFloat} }

// AggAddrArg builds a by-value aggregate argument class.
func AggAddrArg(size, align uint32) ArgTy { return ArgTy{Kind: ArgTyAggAddr, Size: size, Align: align} }

// Param is a function parameter. The ABI delivers its incoming value into Vreg at
// entry (an address for AggAddr); lowering either uses that vreg as the variable's
// initial SSA value or stores/copies it into a slot.
type Param struct {
	Ty   ArgTy
	Vreg Vreg
	Name string // "" if unnamed
}

// SlotKind is what a frame slot (alloca) is for. Informational; all slots are just
// sized, aligned byte ranges.
type SlotKind int

const (
	SlotKindLocal     SlotKind = iota // an address-taken or aggregate local
	SlotKindParam                     // a spilled parameter or a parameter's local copy
	SlotKindTemp                      // a compiler temporary (ternary/&&/|| join, switch value)
	SlotKindVarargBuf                 // a variadic argument buffer
	SlotKindSret                      // the sret result temporary for an aggregate-returning call
	SlotKindExcFrame                  // an on-stack exception frame (for try)
)

// SlotInfo is a frame slot: a sized, aligned byte range in the current function's
// frame.
type SlotInfo struct {
	Size  uint32
	Align uint32
	Kind  SlotKind
	Name  string // source name, kept for diagnostics and the register promoter; "" if none
}

// Func is one function in SSA form.
type Func struct {
	Name    string
	Ret     Ret
	Params  []Param
	Varargs bool
	Slots   []SlotInfo
	Blocks  []Block
	Entry   BlockId
	// NVregs is one past the highest Vreg used, so consumers can size a register file.
	NVregs uint32
}

// Block is a basic block: optional phi nodes, a straight-line instruction list, and
// a single terminator.
type Block struct {
	ID    BlockId
	Phis  []Phi
	Insts []Inst
	Term  Term
}

// PhiArg is one (predecessor, value) pair of a Phi.
type PhiArg struct {
	Pred BlockId
	Val  Val
}

// Phi is a phi node: at block entry, Dst takes the value flowing in from whichever
// predecessor control came from. There is exactly one PhiArg per predecessor block.
type Phi struct {
	Dst  Vreg
	Ty   Ty
	Args []PhiArg
}

// Global is a global variable: a sized, aligned byte range, zero-initialized (BSS).
// A non-zero source initializer is lowered to runtime stores in @entry, so the IR
// carries only the layout.
type Global struct {
	Name     string
	Size     uint32
	Align    uint32
	IsPublic bool
}
