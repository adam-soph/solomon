package analysis

// This file holds the static language knowledge the server has independent of any
// parse: the built-in scalar types and the reserved keywords, each with a short
// description used for hover and completion documentation. The lists mirror
// token.Keyword / ast.PrimType in the compiler; keep them in sync if the language
// surface changes.

// Builtin is one built-in scalar type.
type Builtin struct {
	Name string
	Doc  string
}

// Builtins are HolyC's built-in scalar types. There is no F32 and the default
// integer type is I64.
var Builtins = []Builtin{
	{"U0", "Void / zero-size type (unsigned). Used for functions that return nothing."},
	{"I0", "Void / zero-size type (signed sibling of U0); behaves identically to U0."},
	{"I8", "Signed 8-bit integer."},
	{"U8", "Unsigned 8-bit integer. `U8 *` is HolyC's string type."},
	{"I16", "Signed 16-bit integer."},
	{"U16", "Unsigned 16-bit integer."},
	{"I32", "Signed 32-bit integer."},
	{"U32", "Unsigned 32-bit integer."},
	{"I64", "Signed 64-bit integer — HolyC's default integer type."},
	{"U64", "Unsigned 64-bit integer."},
	{"F64", "64-bit floating point — HolyC's only floating type (no F32)."},
}

// Keyword is one reserved word.
type Keyword struct {
	Name string
	Doc  string
}

// Keywords are HolyC's reserved words (control flow, declarations, exceptions, and
// the reserved-but-unimplemented words the lexer still keeps reserved). Built-in
// type names are kept separately in Builtins.
var Keywords = []Keyword{
	{"if", "Conditional statement."},
	{"else", "Alternative branch of an `if`."},
	{"while", "Pre-test loop."},
	{"do", "Post-test loop, paired with `while`."},
	{"for", "C-style counted loop: `for (init; cond; step)`."},
	{"switch", "Multi-way branch with bounds-checked jump table. `switch [expr]` skips the bounds check."},
	{"sub_switch", "Nested switch that reuses the enclosing switch's range (no bounds check of its own)."},
	{"case", "Switch label. Supports ranges: `case lo ... hi:` and auto-numbered `case:`."},
	{"default", "Switch fall-through label."},
	{"break", "Exit the nearest loop or switch."},
	{"return", "Return from the current function."},
	{"goto", "Jump to a label."},
	{"lock", "`lock { ... }` — make the block's read-modify-write operations atomic across cores."},
	{"class", "Aggregate type definition. Supports single inheritance: `class D : B`."},
	{"union", "Overlapping-field aggregate."},
	{"public", "Make a top-level declaration visible from any file (default is file-private)."},
	{"sizeof", "Compile-time size of a type or expression, in bytes."},
	{"offset", "Compile-time byte offset of a class member: `offset(Class.field)`."},
	{"try", "Begin an exception-guarded block, paired with `catch`."},
	{"catch", "Handle an exception thrown in the preceding `try`."},
	{"throw", "Raise an exception to the nearest enclosing `try`."},
	{"start", "`start:` — switch prologue sub-label (runs on entry, before dispatch)."},
	{"end", "`end:` — switch epilogue sub-label (reached by fall-through; `break` skips it)."},
	{"extern", "Reserved keyword (external linkage); not yet implemented."},
	{"import", "Reserved keyword; not yet implemented."},
	{"reg", "Reserved keyword (register hint); not yet implemented."},
	{"noreg", "Reserved keyword (suppress register allocation); not yet implemented."},
	{"lastclass", "Default-argument value standing for the class-name string of the preceding argument."},
	{"no_warn", "Reserved keyword (suppress a warning); not yet implemented."},
	{"asm", "Reserved keyword (inline assembly); not yet implemented."},
}

// builtinDoc returns the documentation for a built-in type name, or "" if name is
// not one.
func builtinDoc(name string) string {
	for _, b := range Builtins {
		if b.Name == name {
			return b.Doc
		}
	}
	return ""
}

// keywordDoc returns the documentation for a reserved word, or "" if name is not
// one.
func keywordDoc(name string) string {
	for _, k := range Keywords {
		if k.Name == name {
			return k.Doc
		}
	}
	return ""
}
