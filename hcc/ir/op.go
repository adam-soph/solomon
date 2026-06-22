package ir

// BinOp is an arithmetic / bitwise / shift binary operator. Comparisons are Cmp /
// CondCmp; logical &&/|| are lowered to control flow.
type BinOp int

const (
	BinAdd BinOp = iota
	BinSub
	BinMul
	BinDiv
	BinMod
	BinBitAnd
	BinBitOr
	BinBitXor
	BinShl
	BinShr
	// BinPow is floating-point exponentiation (HolyC's `` ` `` operator). It is
	// always emitted at a float ty; EvalBin computes math.Pow.
	BinPow
)

// UnOp is a unary operator producing a value of the same width as its operand.
type UnOp int

const (
	UnNeg UnOp = iota
	UnBitNot
	// UnPopcount is 64-bit population count, produced only by loop-idiom recognition.
	UnPopcount
)

// CmpOp is a comparison operator.
type CmpOp int

const (
	CmpEq CmpOp = iota
	CmpNe
	CmpLt
	CmpLe
	CmpGt
	CmpGe
)
