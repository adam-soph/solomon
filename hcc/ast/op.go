package ast

// UnOp is a prefix unary operator.
type UnOp int

const (
	UnOpNeg    UnOp = iota // -x
	UnOpPos                // +x
	UnOpNot                // !x
	UnOpBitNot             // ~x
	UnOpDeref              // *x
	UnOpAddrOf             // &x
	UnOpPreInc             // ++x
	UnOpPreDec             // --x
)

var unOpStrings = [...]string{
	UnOpNeg: "-", UnOpPos: "+", UnOpNot: "!", UnOpBitNot: "~",
	UnOpDeref: "*", UnOpAddrOf: "&", UnOpPreInc: "++", UnOpPreDec: "--",
}

func (op UnOp) String() string { return lookupOp(unOpStrings[:], int(op)) }

// PostOp is a postfix unary operator.
type PostOp int

const (
	PostOpInc PostOp = iota // x++
	PostOpDec               // x--
)

var postOpStrings = [...]string{PostOpInc: "++", PostOpDec: "--"}

func (op PostOp) String() string { return lookupOp(postOpStrings[:], int(op)) }

// BinOp is a binary operator.
type BinOp int

const (
	BinOpAdd BinOp = iota
	BinOpSub
	BinOpMul
	BinOpDiv
	BinOpMod
	BinOpEq
	BinOpNe
	BinOpLt
	BinOpGt
	BinOpLe
	BinOpGe
	BinOpAnd    // &&
	BinOpOr     // ||
	BinOpLogXor // ^^ (logical XOR; non-short-circuiting, result 0/1)
	BinOpBitAnd
	BinOpBitOr
	BinOpBitXor
	BinOpShl
	BinOpShr
	BinOpPow // ` (HolyC backtick exponentiation; result F64)
)

var binOpStrings = [...]string{
	BinOpAdd: "+", BinOpSub: "-", BinOpMul: "*", BinOpDiv: "/", BinOpMod: "%",
	BinOpEq: "==", BinOpNe: "!=", BinOpLt: "<", BinOpGt: ">", BinOpLe: "<=", BinOpGe: ">=",
	BinOpAnd: "&&", BinOpOr: "||", BinOpLogXor: "^^", BinOpBitAnd: "&", BinOpBitOr: "|", BinOpBitXor: "^",
	BinOpShl: "<<", BinOpShr: ">>", BinOpPow: "`",
}

func (op BinOp) String() string { return lookupOp(binOpStrings[:], int(op)) }

// AssignOp is a simple or compound assignment operator.
type AssignOp int

const (
	AssignOpAssign AssignOp = iota // =
	AssignOpAdd                    // +=
	AssignOpSub                    // -=
	AssignOpMul                    // *=
	AssignOpDiv                    // /=
	AssignOpMod                    // %=
	AssignOpBitAnd                 // &=
	AssignOpBitOr                  // |=
	AssignOpBitXor                 // ^=
	AssignOpShl                    // <<=
	AssignOpShr                    // >>=
)

var assignOpStrings = [...]string{
	AssignOpAssign: "=", AssignOpAdd: "+=", AssignOpSub: "-=", AssignOpMul: "*=",
	AssignOpDiv: "/=", AssignOpMod: "%=", AssignOpBitAnd: "&=", AssignOpBitOr: "|=",
	AssignOpBitXor: "^=", AssignOpShl: "<<=", AssignOpShr: ">>=",
}

func (op AssignOp) String() string { return lookupOp(assignOpStrings[:], int(op)) }

// lookupOp indexes a per-operator spelling table for the operator String methods,
// returning "?" for an out-of-range value.
func lookupOp(table []string, i int) string {
	if i < 0 || i >= len(table) {
		return "?"
	}
	return table[i]
}
