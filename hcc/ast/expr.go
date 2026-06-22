package ast

import (
	"slices"

	"github.com/adam-soph/solomon/hcc/source"
)

// ExprKind is the shape of an expression: one of the expression structs (IntLit,
// BinaryExpr, …). It is a defined type whose underlying type is the empty
// interface, so it holds any value; inspect it with a type switch.
type ExprKind any

// Expr is an expression node: its shape (Kind), its source span, and — after
// semantic analysis — its inferred type (Ty, nil until sema runs).
type Expr struct {
	Kind ExprKind
	Span source.Span
	// Ty is the inferred type, set in place by semantic analysis; nil until then.
	Ty Type
}

// NewExpr builds an expression node with no inferred type yet.
func NewExpr(kind ExprKind, span source.Span) *Expr {
	return &Expr{Kind: kind, Span: span}
}

// calls reports whether this expression (or a child) calls a function named in
// names. A nil receiver — an absent optional child — is false.
func (e *Expr) calls(names []string) bool {
	if e == nil {
		return false
	}
	switch k := e.Kind.(type) {
	case *CallExpr:
		if id, ok := k.Callee.Kind.(*Ident); ok && slices.Contains(names, id.Name) {
			return true
		}
		return k.Callee.calls(names) || k.Args.calls(names)
	case *UnaryExpr:
		return k.Expr.calls(names)
	case *PostfixExpr:
		return k.Expr.calls(names)
	case *CastExpr:
		return k.Expr.calls(names)
	case *BinaryExpr:
		return k.Lhs.calls(names) || k.Rhs.calls(names)
	case *AssignExpr:
		return k.Target.calls(names) || k.Value.calls(names)
	case *IndexExpr:
		return k.Base.calls(names) || k.Index.calls(names)
	case *MemberExpr:
		return k.Base.calls(names)
	case *InitList:
		return k.Elems.calls(names)
	case *CommaExpr:
		return k.Exprs.calls(names)
	case *DesignatedInit:
		for _, f := range k.Fields {
			if f.Value.calls(names) {
				return true
			}
		}
		return false
	default:
		// Literals, Ident, Sizeof, Offset: nothing to recurse into. (A Sizeof's
		// expression operand is deliberately not walked.)
		return false
	}
}

// usesIdent reports whether this expression (or a child) references one of names
// as a bare identifier. A nil receiver is false.
func (e *Expr) usesIdent(names []string) bool {
	if e == nil {
		return false
	}
	switch k := e.Kind.(type) {
	case *Ident:
		return slices.Contains(names, k.Name)
	case *CallExpr:
		return k.Callee.usesIdent(names) || k.Args.usesIdent(names)
	case *UnaryExpr:
		return k.Expr.usesIdent(names)
	case *PostfixExpr:
		return k.Expr.usesIdent(names)
	case *CastExpr:
		return k.Expr.usesIdent(names)
	case *BinaryExpr:
		return k.Lhs.usesIdent(names) || k.Rhs.usesIdent(names)
	case *AssignExpr:
		return k.Target.usesIdent(names) || k.Value.usesIdent(names)
	case *IndexExpr:
		return k.Base.usesIdent(names) || k.Index.usesIdent(names)
	case *MemberExpr:
		return k.Base.usesIdent(names)
	case *InitList:
		return k.Elems.usesIdent(names)
	case *CommaExpr:
		return k.Exprs.usesIdent(names)
	case *DesignatedInit:
		for _, f := range k.Fields {
			if f.Value.usesIdent(names) {
				return true
			}
		}
		return false
	default:
		// Literals, Sizeof, Offset: nothing to recurse into.
		return false
	}
}

// Exprs is a list of expressions (call arguments, an init list, a comma
// sequence). A defined type (not a []*Expr alias) so the AST queries can hang off
// it as methods; a plain []*Expr is still assignable to it.
type Exprs []*Expr

// calls reports whether any expression in the list calls a function named in names.
func (es Exprs) calls(names []string) bool {
	for _, e := range es {
		if e.calls(names) {
			return true
		}
	}
	return false
}

// usesIdent reports whether any expression references one of names as an identifier.
func (es Exprs) usesIdent(names []string) bool {
	for _, e := range es {
		if e.usesIdent(names) {
			return true
		}
	}
	return false
}

// IntLit is an integer literal, already parsed.
type IntLit struct {
	Value int64
}

// FloatLit is a floating-point literal (HolyC only has F64).
type FloatLit struct {
	Value float64
}

// StrLit is a string literal with escapes already resolved.
type StrLit struct {
	Value string
}

// CharLit is a character constant: HolyC packs up to 8 chars little-endian into
// an I64, e.g. 'AB' == 0x4241.
type CharLit struct {
	Value int64
}

// Ident is an identifier (not a keyword).
type Ident struct {
	Name string
}

// UnaryExpr is a prefix unary operation, e.g. -x or *p.
type UnaryExpr struct {
	Op   UnOp
	Expr *Expr
}

// PostfixExpr is a postfix unary operation, e.g. x++.
type PostfixExpr struct {
	Op   PostOp
	Expr *Expr
}

// BinaryExpr is a binary operation, e.g. a + b.
type BinaryExpr struct {
	Op  BinOp
	Lhs *Expr
	Rhs *Expr
}

// AssignExpr is a simple or compound assignment, e.g. x = y or x += y.
type AssignExpr struct {
	Op     AssignOp
	Target *Expr
	Value  *Expr
}

// CallExpr is a function call, callee(args...).
type CallExpr struct {
	Callee *Expr
	Args   Exprs
}

// IndexExpr is an array/pointer subscript, base[index].
type IndexExpr struct {
	Base  *Expr
	Index *Expr
}

// MemberExpr is a field access, base.field or base->field.
type MemberExpr struct {
	Base  *Expr
	Field string
	Arrow bool // true for `->`, false for `.`
}

// CastExpr is a type cast, (Ty)expr.
type CastExpr struct {
	Ty   Type
	Expr *Expr
}

// SizeofExpr is sizeof(Type) or sizeof(expr); exactly one of Type/Expr is set.
// The size is computed at compile time (for an expr, from its inferred type).
type SizeofExpr struct {
	Type Type
	Expr *Expr
}

// OffsetExpr is offset(ClassName.field[.field...]) — the compile-time byte
// offset of a (possibly nested) member, HolyC's equivalent of C's offsetof.
type OffsetExpr struct {
	Class string
	Path  []string
}

// InitList is a brace-enclosed aggregate initializer, e.g. {1, 2, 3} or
// {{1,2},{3,4}}. Valid only as a variable or field initializer.
type InitList struct {
	Elems Exprs
}

// DesignatedInit is a brace-enclosed designated initializer, e.g. {.x = 1,
// .y = 2}. Fields may appear in any order; omitted ones default to zero. Valid
// only for class types.
type DesignatedInit struct {
	Fields []FieldInit
}

// CommaExpr is a comma-separated sequence. At statement level this is also
// HolyC's implicit print: `"x = %d\n", x` is a CommaExpr of [StrLit, Ident].
type CommaExpr struct {
	Exprs Exprs
}

// FieldInit is one `.name = value` entry of a DesignatedInit.
type FieldInit struct {
	Name  string
	Value *Expr
}

// LastClassExpr is HolyC's `lastclass`, used as a parameter's default value
// (`U8 *cn = lastclass`). At each call site it stands for the class-name string of
// the preceding argument; lowering resolves it to that string literal. Its static
// type is U8*. Outside a default it has no preceding argument and lowers to "".
type LastClassExpr struct{}
