package ast

import "github.com/adam-soph/solomon/hcc/source"

// Declarator is a single declared name with its resolved type and optional
// initialiser. Used for variables and class fields.
type Declarator struct {
	Name string
	Ty   Type
	Init *Expr // nil if none
	Span source.Span
	// IsPublic is the `public` modifier: a top-level global declared public is
	// visible from any file, otherwise it is private to its defining file.
	// Meaningless for locals and class fields.
	IsPublic bool
	// Meta is HolyC member metadata attached to a class field (e.g. `format "%X"`).
	// Nil for ordinary variables and metadata-free fields; surfaced through class
	// reflection (CMemberLst.meta).
	Meta []FieldMeta
}

// FieldMeta is one `key value` member-metadata entry on a class field, where key
// is an identifier (e.g. `format`, `data`) and value is a string or integer
// literal. Exactly one of Str/Int is meaningful, per IsStr.
type FieldMeta struct {
	Key   string
	Str   string
	Int   int64
	IsStr bool
}

// Param is a function parameter.
type Param struct {
	Ty Type
	// Name is "" for an unnamed parameter (prototypes may omit names).
	Name string
	// Default is the default argument value, or nil. HolyC supports defaults.
	Default *Expr
	Span    source.Span
}

// FuncDef is a function definition or prototype. As a top-level item it is a
// statement (used as a Stmt.Kind).
type FuncDef struct {
	Ret     Type
	Name    string
	Params  []Param
	Varargs bool // trailing `...` in the parameter list
	// Body is nil for a prototype (`...;`) and non-nil for a definition (an empty
	// definition body is an empty, non-nil slice). See IsPrototype.
	Body Stmts
	// IsPublic is the `public` modifier: a public function is callable from any
	// file, otherwise it is private to its defining file. Monomorphized generic
	// instances are always public.
	IsPublic bool
}

// IsPrototype reports whether this is a prototype (no body) rather than a
// definition.
func (f *FuncDef) IsPrototype() bool { return f.Body == nil }

// Declares reports whether f declares name as a parameter or as a local (a
// VarDecl anywhere in its body, including nested blocks/loops) — so a use of name
// in f resolves to that local, not a global.
func (f *FuncDef) Declares(name string) bool {
	for _, p := range f.Params {
		if p.Name == name {
			return true
		}
	}
	return f.Body.declares(name)
}

// ClassDef is a `class` or `union` definition. As a top-level item it is a
// statement (used as a Stmt.Kind).
type ClassDef struct {
	IsUnion bool
	Name    string
	Base    string // `class Foo : Bar` inheritance; "" if none
	Fields  []Declarator
	// IsPublic is the `public` modifier. Compiler-synthesized aggregates and
	// monomorphized generic instances are always public.
	IsPublic bool
}
