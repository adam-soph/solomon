package ast

import "github.com/adam-soph/solomon/hcc/source"

// StmtKind is the shape of a statement: one of the statement structs (IfStmt,
// BlockStmt, …), or *FuncDef / *ClassDef, which are statements at top level. It
// is a defined type whose underlying type is the empty interface, so it holds any
// value; inspect it with a type switch.
type StmtKind any

// Stmt is a statement node: its shape (Kind) plus its source span.
type Stmt struct {
	Kind StmtKind
	Span source.Span
}

// NewStmt builds a statement node.
func NewStmt(kind StmtKind, span source.Span) *Stmt {
	return &Stmt{Kind: kind, Span: span}
}

// The query methods below recurse over a statement via a type switch on its kind.
// A nil receiver — an absent optional child (e.g. a missing else/for-init) — is
// treated as "no node", so callers need no nil guards.

// calls reports whether this statement (or a descendant) calls a function in names.
func (s *Stmt) calls(names []string) bool {
	if s == nil {
		return false
	}
	switch k := s.Kind.(type) {
	case *ExprStmt:
		return k.Expr.calls(names)
	case *BlockStmt:
		return k.Stmts.calls(names)
	case *LockStmt:
		return k.Body.calls(names)
	case *VarDecl:
		for _, d := range k.Decls {
			if d.Init.calls(names) {
				return true
			}
		}
		return false
	case *IfStmt:
		return k.Cond.calls(names) || k.Then.calls(names) || k.Else.calls(names)
	case *WhileStmt:
		return k.Cond.calls(names) || k.Body.calls(names)
	case *SwitchStmt:
		return k.Cond.calls(names) || k.Body.calls(names)
	case *DoWhileStmt:
		return k.Body.calls(names) || k.Cond.calls(names)
	case *ForStmt:
		return k.Init.calls(names) || k.Cond.calls(names) ||
			k.Step.calls(names) || k.Body.calls(names)
	case *CaseStmt:
		return k.Lo.calls(names) || k.Hi.calls(names)
	case *ReturnStmt:
		return k.Value.calls(names)
	case *FuncDef:
		return k.Body.calls(names)
	case *TryStmt:
		return k.Body.calls(names) || k.Handler.calls(names)
	case *ThrowStmt:
		return k.Value.calls(names)
	default:
		return false
	}
}

// usesIdent reports whether this statement (or a descendant) references one of
// names as a bare identifier.
func (s *Stmt) usesIdent(names []string) bool {
	if s == nil {
		return false
	}
	switch k := s.Kind.(type) {
	case *ExprStmt:
		return k.Expr.usesIdent(names)
	case *BlockStmt:
		return k.Stmts.usesIdent(names)
	case *LockStmt:
		return k.Body.usesIdent(names)
	case *VarDecl:
		for _, d := range k.Decls {
			if d.Init.usesIdent(names) {
				return true
			}
		}
		return false
	case *IfStmt:
		return k.Cond.usesIdent(names) || k.Then.usesIdent(names) || k.Else.usesIdent(names)
	case *WhileStmt:
		return k.Cond.usesIdent(names) || k.Body.usesIdent(names)
	case *SwitchStmt:
		return k.Cond.usesIdent(names) || k.Body.usesIdent(names)
	case *DoWhileStmt:
		return k.Body.usesIdent(names) || k.Cond.usesIdent(names)
	case *ForStmt:
		return k.Init.usesIdent(names) || k.Cond.usesIdent(names) ||
			k.Step.usesIdent(names) || k.Body.usesIdent(names)
	case *CaseStmt:
		return k.Lo.usesIdent(names) || k.Hi.usesIdent(names)
	case *ReturnStmt:
		return k.Value.usesIdent(names)
	case *FuncDef:
		return k.Body.usesIdent(names)
	case *TryStmt:
		return k.Body.usesIdent(names) || k.Handler.usesIdent(names)
	case *ThrowStmt:
		return k.Value.usesIdent(names)
	default:
		return false
	}
}

// declares reports whether this statement declares name (a VarDecl, recursing
// into nested blocks/loops).
func (s *Stmt) declares(name string) bool {
	if s == nil {
		return false
	}
	switch k := s.Kind.(type) {
	case *VarDecl:
		for _, d := range k.Decls {
			if d.Name == name {
				return true
			}
		}
		return false
	case *BlockStmt:
		return k.Stmts.declares(name)
	case *LockStmt:
		return k.Body.declares(name)
	case *IfStmt:
		return k.Then.declares(name) || k.Else.declares(name)
	case *WhileStmt:
		return k.Body.declares(name)
	case *DoWhileStmt:
		return k.Body.declares(name)
	case *SwitchStmt:
		return k.Body.declares(name)
	case *ForStmt:
		return k.Init.declares(name) || k.Body.declares(name)
	case *TryStmt:
		return k.Body.declares(name) || k.Handler.declares(name)
	default:
		return false
	}
}

// hasExceptions reports whether this statement (or a descendant) contains a
// try/throw.
func (s *Stmt) hasExceptions() bool {
	if s == nil {
		return false
	}
	switch k := s.Kind.(type) {
	case *TryStmt, *ThrowStmt:
		return true
	case *BlockStmt:
		return k.Stmts.hasExceptions()
	case *LockStmt:
		return k.Body.hasExceptions()
	case *IfStmt:
		return k.Then.hasExceptions() || k.Else.hasExceptions()
	case *WhileStmt:
		return k.Body.hasExceptions()
	case *DoWhileStmt:
		return k.Body.hasExceptions()
	case *ForStmt:
		return k.Body.hasExceptions()
	case *SwitchStmt:
		return k.Body.hasExceptions()
	case *FuncDef:
		return k.Body.hasExceptions()
	default:
		return false
	}
}

// Stmts is a list of statements (a function body, a block, a switch arm). A
// defined type (not a []*Stmt alias) so the AST queries can hang off it as
// methods; a plain []*Stmt is still assignable to it.
type Stmts []*Stmt

// calls reports whether any statement in the list calls a function named in names.
func (ss Stmts) calls(names []string) bool {
	for _, s := range ss {
		if s.calls(names) {
			return true
		}
	}
	return false
}

// usesIdent reports whether any statement references one of names as an identifier.
func (ss Stmts) usesIdent(names []string) bool {
	for _, s := range ss {
		if s.usesIdent(names) {
			return true
		}
	}
	return false
}

// declares reports whether any statement declares name.
func (ss Stmts) declares(name string) bool {
	for _, s := range ss {
		if s.declares(name) {
			return true
		}
	}
	return false
}

// hasExceptions reports whether any statement contains a try/throw.
func (ss Stmts) hasExceptions() bool {
	for _, s := range ss {
		if s.hasExceptions() {
			return true
		}
	}
	return false
}

// UsesFsOrExceptions reports whether any statement references Fs or contains a
// try/throw. Backends use this per function to decide whether to set up that
// function's Fs access.
func (ss Stmts) UsesFsOrExceptions() bool {
	fs := []string{"Fs"}
	for _, s := range ss {
		if s.usesIdent(fs) || s.hasExceptions() {
			return true
		}
	}
	return false
}

// EmptyStmt is a lone `;`.
type EmptyStmt struct{}

// ExprStmt is an expression evaluated for its side effects.
type ExprStmt struct {
	Expr *Expr
}

// BlockStmt is a brace-enclosed sequence of statements.
type BlockStmt struct {
	Stmts Stmts
}

// LockStmt is HolyC's `lock { … }`: a block whose read-modify-write operations are
// atomic across cores (LOCK-prefixed). It scopes like a block; on the synchronous
// interpreter the body already runs atomically.
type LockStmt struct {
	Body Stmts
}

// VarDecl declares one or more variables.
type VarDecl struct {
	Decls []Declarator
}

// IfStmt is an if/else statement.
type IfStmt struct {
	Cond *Expr
	Then *Stmt
	Else *Stmt // nil if no else
}

// WhileStmt is a while loop.
type WhileStmt struct {
	Cond *Expr
	Body *Stmt
}

// DoWhileStmt is a do/while loop.
type DoWhileStmt struct {
	Body *Stmt
	Cond *Expr
}

// ForStmt is a C-style for loop. Init, Cond, and Step are each nil if absent.
type ForStmt struct {
	Init *Stmt // nil if absent
	Cond *Expr // nil if absent
	Step *Expr // nil if absent
	Body *Stmt
}

// SwitchStmt is a switch statement. NoBounds is HolyC's `switch [expr] { … }`
// form, which omits the range/bounds check before the jump-table dispatch (faster,
// but undefined if the value falls outside the case range). The interpreter treats
// it like the checked form; a native backend may elide the bounds check.
//
// Sub marks HolyC's `sub_switch (expr) { … }`: a nested switch that must appear
// within an enclosing switch and that skips its own bounds check (it relies on the
// parent's range), giving hierarchical dispatch. It is otherwise an ordinary switch
// — same case/range/default/start:/end:/break machinery — so it lowers identically.
type SwitchStmt struct {
	Cond     *Expr
	Body     *Stmt
	NoBounds bool
	Sub      bool
}

// CaseStmt is a `case` label. Hi is set for HolyC range labels:
// `case lo ... hi:`. Lo is nil for a numberless `case:`, whose value is the next
// integer after the previous case (the first such case is 0); auto-numbering is
// resolved during lowering and requires constant case labels.
type CaseStmt struct {
	Lo *Expr
	Hi *Expr // nil for a single-value case
}

// DefaultStmt is a switch `default:` label.
type DefaultStmt struct{}

// SwitchStart is HolyC's `start:` switch sub-label: the start of a switch
// prologue (statements that run on entry, before dispatch).
type SwitchStart struct{}

// SwitchEnd is HolyC's `end:` switch sub-label: the start of a switch epilogue
// (statements reached by fall-through; a `break` skips them).
type SwitchEnd struct{}

// BreakStmt is a `break` statement.
type BreakStmt struct{}

// ReturnStmt is a `return` statement; Value is nil for a bare `return;`.
type ReturnStmt struct{ Value *Expr }

// GotoStmt is a `goto Label` statement.
type GotoStmt struct{ Label string }

// LabelStmt is a `Name:` goto target.
type LabelStmt struct{ Name string }

// IncludeStmt is a `#include "..."` directive surviving into the AST.
type IncludeStmt struct{ Path string }

// TryStmt is `try { body } catch { handler }`. If body (or anything it calls)
// throws, control transfers to handler, where the thrown value is Fs->except_ch.
// The catch block takes no parameter (HolyC form).
type TryStmt struct {
	Body    Stmts
	Handler Stmts
}

// ThrowStmt is `throw expr;`, raising an exception carrying expr's value (coerced
// to I64) to the nearest enclosing try. A bare `throw;` (Value nil) re-raises the
// current Fs->except_ch.
type ThrowStmt struct{ Value *Expr }
