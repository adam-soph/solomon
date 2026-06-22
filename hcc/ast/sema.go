// Semantic analysis for HolyC: name resolution, type inference, and validity
// checks over the parsed Program, driven by an Analyzer.
//
// HolyC is weakly typed and C-like. The default integer is I64, pointers and
// integers convert freely, and comparison and logical results are I64. The
// analyzer is permissive about scalar conversions and focuses on catching genuine
// mistakes:
//
//   - use of undeclared variables, unknown types, and unknown fields,
//   - redeclaration of variables, parameters, fields, functions, and types,
//   - break/continue/case/default used out of context,
//   - goto to a label that does not exist in the function,
//   - return that disagrees with the function's return type,
//   - non-scalar conditions, indexing non-pointers, member access on
//     non-aggregates, assigning to non-lvalues, and & of non-lvalues.
//
// Analysis does not stop at the first error: all errors are collected, each
// carrying a source position. It annotates each Expr.Ty in place. Layout is a
// separate pass (see Layout); sema does not run it.

package ast

import (
	"fmt"
	"strings"

	"github.com/adam-soph/solomon/hcc/source"
)

// SemaErrorItem is a single semantic error with the source position where it was
// detected.
type SemaErrorItem struct {
	Message string
	Pos     source.Pos
}

func (e SemaErrorItem) Error() string {
	return fmt.Sprintf("semantic error at %s: %s", e.Pos, e.Message)
}

// SemaError is the sema pass's error: all the diagnostics it found, accumulated
// into one value (sema reports every error, not just the first). It is still one
// error type, so it composes with the other passes; a caller can type-test
// (errors.As) to tell a sema failure apart from a lexer/preprocessor/parser one.
type SemaError struct {
	Errors []SemaErrorItem
}

func (e *SemaError) Error() string {
	var b strings.Builder
	for _, it := range e.Errors {
		b.WriteString(it.Error())
		b.WriteByte('\n')
	}
	fmt.Fprintf(&b, "%d error(s)", len(e.Errors))
	return b.String()
}

// fieldEntry is one class/union field, flattened for lookup, keeping its source
// position so type-reference errors can point at it.
type fieldEntry struct {
	name string
	ty   Type
	pos  source.Pos
}

// typeDef is a class or union definition, flattened for field lookup.
type typeDef struct {
	fields   []fieldEntry
	base     string     // "" if none
	basePos  source.Pos // position of the definition, for base-class errors
	file     int        // Span.File the type was defined in, for file-scoped visibility
	isPublic bool
}

// funcSig is a function signature.
type funcSig struct {
	ret        Type
	params     []Type // declared parameter types, for &Func function-pointer types
	hasDefault []bool // per-parameter: whether it has a default value (any position)
	required   int    // parameters that must be supplied (those without a default)
	total      int    // total declared parameter count
	varargs    bool
	defined    bool // whether a definition (not just a prototype) has been seen
	file       int  // Span.File the function was first declared in
	isPublic   bool // whether any declaration was marked public
}

// analyzer runs semantic analysis; the package-level Check function is its single
// public entry point. It annotates each Expr.Ty in place and returns a *SemaError
// carrying every diagnostic, or nil. An analyzer is single-use.
type analyzer struct {
	errors         []SemaErrorItem
	types          map[string]*typeDef
	funcs          map[string]*funcSig
	scopes         []map[string]Type // lexical scopes; scopes[0] is global
	globalFiles    map[string]int    // defining file of each global, for visibility
	globalIsPublic map[string]bool   // whether each global was declared public
	curRet         Type              // return type of the function being checked
	inFunction     bool              // whether a function is currently being checked
	loopDepth      int
	switchDepth    int
	// labelScopes is the stack of label sets: labels declared directly in the
	// current block and each enclosing block. A goto is valid iff its target is in
	// one of these.
	labelScopes []map[string]struct{}
	files       []source.Fileinfo // the program's source-file table, for _-privacy
	curFile     int               // file of the top-level item being checked (type-ref site)
	inGenerated bool              // whether the current item is compiler-generated
}

// newAnalyzer builds a fresh analyzer.
func newAnalyzer() *analyzer {
	return &analyzer{
		types:          map[string]*typeDef{},
		funcs:          map[string]*funcSig{},
		globalFiles:    map[string]int{},
		globalIsPublic: map[string]bool{},
	}
}

// Check resolves names and type-checks prog (and computes layouts), annotating
// each Expr.Ty in place. It returns a *SemaError carrying every diagnostic found,
// or nil if the program is well-formed. It is the single public entry point for
// the sema pass.
func Check(prog *Program) error {
	return newAnalyzer().check(prog)
}

func (a *analyzer) check(prog *Program) error {
	a.run(prog)
	if len(a.errors) > 0 {
		return &SemaError{Errors: a.errors}
	}
	return nil
}

func (a *analyzer) run(prog *Program) {
	a.files = prog.Files
	a.scopes = append(a.scopes, map[string]Type{}) // global scope
	// `envp` is the implicit environment global: U8** (a NULL-terminated array of
	// "KEY=VALUE" strings). Unlike argc/argv it has a single meaning, so it is a
	// plain global in scope everywhere. `Fs` is the current task/thread context,
	// CTask*/KTask* (it holds the exception state read inside catch).
	a.scopes[0]["envp"] = &PtrType{Elem: &PtrType{Elem: PrimTypeU8}}
	a.scopes[0]["Fs"] = &PtrType{Elem: &NamedType{Name: "KTask"}}
	a.collectTypes(prog)
	a.collectFuncs(prog)
	a.validateTypeRefs()
	a.checkPublicSignatures(prog)
	a.labelScopes = append(a.labelScopes, directLabels(prog.Items))
	for _, item := range prog.Items {
		a.checkTopItem(item)
	}
	a.labelScopes = a.labelScopes[:len(a.labelScopes)-1]
	a.scopes = a.scopes[:len(a.scopes)-1]
}

func (a *analyzer) error(pos source.Pos, msg string) {
	a.errors = append(a.errors, SemaErrorItem{Message: msg, Pos: pos})
}

// ---- collection passes ----

func (a *analyzer) collectTypes(prog *Program) {
	for _, item := range prog.Items {
		c, ok := item.Kind.(*ClassDef)
		if !ok {
			continue
		}
		if _, exists := a.types[c.Name]; exists {
			a.error(item.Span.Pos, fmt.Sprintf("redefinition of type `%s`", c.Name))
			continue
		}
		fields := make([]fieldEntry, 0, len(c.Fields))
		for _, d := range c.Fields {
			fields = append(fields, fieldEntry{name: d.Name, ty: d.Ty, pos: d.Span.Pos})
		}
		a.types[c.Name] = &typeDef{
			fields:   fields,
			base:     c.Base,
			basePos:  item.Span.Pos,
			file:     item.Span.File,
			isPublic: c.IsPublic,
		}
	}
}

func (a *analyzer) collectFuncs(prog *Program) {
	for _, item := range prog.Items {
		f, ok := item.Kind.(*FuncDef)
		if !ok {
			continue
		}
		required := 0
		for _, p := range f.Params {
			if p.Default == nil {
				required++
			}
		}
		hasBody := f.Body != nil
		if existing, exists := a.funcs[f.Name]; exists {
			if existing.defined && hasBody {
				a.error(item.Span.Pos, fmt.Sprintf("redefinition of function `%s`", f.Name))
				continue
			}
			// A prototype followed by a definition (or vice versa) is fine. Mark it
			// defined if either is, and public if any declaration was public.
			existing.defined = existing.defined || hasBody
			existing.isPublic = existing.isPublic || f.IsPublic
			continue
		}
		params := make([]Type, 0, len(f.Params))
		hasDefault := make([]bool, 0, len(f.Params))
		for _, p := range f.Params {
			params = append(params, p.Ty)
			hasDefault = append(hasDefault, p.Default != nil)
		}
		a.funcs[f.Name] = &funcSig{
			ret:        f.Ret,
			params:     params,
			hasDefault: hasDefault,
			required:   required,
			total:      len(f.Params),
			varargs:    f.Varargs,
			defined:    hasBody,
			file:       item.Span.File,
			isPublic:   f.IsPublic,
		}
	}
}

// validateTypeRefs confirms field and base-class type references exist, after all
// types are registered. Each reference is checked for existence and _-privacy
// against the file of the class that declares it.
func (a *analyzer) validateTypeRefs() {
	type ref struct {
		ty   Type
		pos  source.Pos
		file int
	}
	type baseRef struct {
		name string
		pos  source.Pos
	}
	var refs []ref
	var baseRefs []baseRef
	for _, def := range a.types {
		for _, f := range def.fields {
			refs = append(refs, ref{ty: f.ty, pos: f.pos, file: def.file})
		}
		if def.base != "" {
			baseRefs = append(baseRefs, baseRef{name: def.base, pos: def.basePos})
		}
	}
	for _, r := range refs {
		a.curFile = r.file // drives nested checks, e.g. a global in an array dimension
		a.resolveType(r.ty, r.pos, r.file)
	}
	for _, b := range baseRefs {
		if _, ok := a.types[b.name]; !ok {
			a.error(b.pos, fmt.Sprintf("unknown base type `%s`", b.name))
		}
	}
}

// checkPublicSignatures enforces that a public function does not expose a
// non-public type through its return type: a caller in another file could call it
// but couldn't name the result.
func (a *analyzer) checkPublicSignatures(prog *Program) {
	for _, item := range prog.Items {
		// Compiler-generated functions (monomorphized instances) are trusted.
		if item.Span.File == GeneratedFile {
			continue
		}
		f, ok := item.Kind.(*FuncDef)
		if !ok || !f.IsPublic {
			continue
		}
		if n, ok := a.firstPrivateNamed(f.Ret); ok {
			a.error(item.Span.Pos, fmt.Sprintf(
				"`public` function `%s` returns non-`public` type `%s`; declare `%s` `public` so callers can name the result",
				f.Name, n, n))
		}
	}
}

// firstPrivateNamed is the name of the first non-public named class/union reachable
// in ty by peeling pointers and arrays, or false if every named component is public
// (or built-in).
func (a *analyzer) firstPrivateNamed(ty Type) (string, bool) {
	switch t := ty.(type) {
	case *NamedType:
		if td, ok := a.types[t.Name]; ok && !td.isPublic {
			return t.Name, true
		}
		return "", false
	case *PtrType:
		return a.firstPrivateNamed(t.Elem)
	case *ArrayType:
		return a.firstPrivateNamed(t.Elem)
	default:
		return "", false
	}
}

// ---- scope helpers ----

func (a *analyzer) pushScope() { a.scopes = append(a.scopes, map[string]Type{}) }
func (a *analyzer) popScope()  { a.scopes = a.scopes[:len(a.scopes)-1] }

// declare declares a variable in the current scope, reporting a redeclaration if
// the name already exists at this level. isPublic is meaningful only on globals; a
// public local is an error.
func (a *analyzer) declare(name string, ty Type, pos source.Pos, isPublic bool) {
	isGlobal := len(a.scopes) == 1
	if isPublic && !isGlobal {
		a.error(pos, "`public` is only allowed on top-level declarations")
	}
	scope := a.scopes[len(a.scopes)-1]
	if _, exists := scope[name]; exists {
		a.error(pos, fmt.Sprintf("redeclaration of `%s`", name))
		return
	}
	scope[name] = ty
	if isGlobal {
		a.globalFiles[name] = a.curFile
		a.globalIsPublic[name] = isPublic
	}
}

func (a *analyzer) lookupVar(name string) Type {
	for i := len(a.scopes) - 1; i >= 0; i-- {
		if t, ok := a.scopes[i][name]; ok {
			return t
		}
	}
	return nil
}

// ---- type resolution ----

// resolveType confirms a type's named parts exist, reporting and continuing
// otherwise. refFile is the Span.File of the site that uses the type, so _-privacy
// is checked against the exact reference location.
func (a *analyzer) resolveType(ty Type, pos source.Pos, refFile int) {
	switch t := ty.(type) {
	case *NamedType:
		if td, ok := a.types[t.Name]; ok {
			a.checkVisibility(td.isPublic, td.file, refFile, t.Name, pos)
		} else {
			a.error(pos, fmt.Sprintf("unknown type `%s`", t.Name))
		}
	case *PtrType:
		a.resolveType(t.Elem, pos, refFile)
	case *ArrayType:
		a.resolveType(t.Elem, pos, refFile)
		if t.Size != nil {
			dt := a.checkExpr(t.Size)
			if !isInteger(dt) {
				a.error(t.Size.Span.Pos, "array size must be an integer")
			}
		}
	}
}

// ---- top-level & statements ----

func (a *analyzer) checkTopItem(item *Stmt) {
	// Type references inside this item are checked for file-scoped visibility
	// against this item's file. A generated (monomorphized) item is trusted.
	a.curFile = item.Span.File
	a.inGenerated = item.Span.File == GeneratedFile
	switch k := item.Kind.(type) {
	case *FuncDef:
		a.checkFunction(k)
	case *ClassDef, *IncludeStmt:
		// nothing
	default:
		a.checkStmt(item)
	}
}

func (a *analyzer) checkFunction(f *FuncDef) {
	if f.Body == nil {
		return // prototype: nothing to check
	}
	a.resolveType(f.Ret, source.Pos{}, a.curFile)
	a.curRet = f.Ret
	a.inFunction = true

	a.labelScopes = append(a.labelScopes, directLabels(f.Body))
	a.pushScope()
	for _, p := range f.Params {
		a.resolveType(p.Ty, p.Span.Pos, p.Span.File)
		if IsVoid(p.Ty) {
			a.error(p.Span.Pos, "parameter cannot have a void type")
		}
		if p.Default != nil {
			a.checkExpr(p.Default)
		}
		if p.Name != "" {
			a.declare(p.Name, decay(p.Ty), p.Span.Pos, false)
		}
	}
	// A `...` function gets the implicit HolyC varargs locals: I64 argc (the count)
	// and I64 *argv (the raw 8-byte slots).
	if f.Varargs {
		pos := source.Pos{}
		if len(f.Params) > 0 {
			pos = f.Params[0].Span.Pos
		}
		a.declare("argc", PrimTypeI64, pos, false)
		a.declare("argv", &PtrType{Elem: PrimTypeI64}, pos, false)
	}
	for _, stmt := range f.Body {
		a.checkStmt(stmt)
	}
	a.popScope()
	a.labelScopes = a.labelScopes[:len(a.labelScopes)-1]
	a.curRet = nil
	a.inFunction = false
}

func (a *analyzer) checkStmt(stmt *Stmt) {
	switch k := stmt.Kind.(type) {
	case *EmptyStmt, *LabelStmt, *IncludeStmt:
		// nothing
	case *ExprStmt:
		a.checkExpr(k.Expr)
	case *BlockStmt:
		a.labelScopes = append(a.labelScopes, directLabels(k.Stmts))
		a.pushScope()
		for _, s := range k.Stmts {
			a.checkStmt(s)
		}
		a.popScope()
		a.labelScopes = a.labelScopes[:len(a.labelScopes)-1]
	case *LockStmt:
		a.labelScopes = append(a.labelScopes, directLabels(k.Body))
		a.pushScope()
		for _, s := range k.Body {
			a.checkStmt(s)
		}
		a.popScope()
		a.labelScopes = a.labelScopes[:len(a.labelScopes)-1]
	case *VarDecl:
		for i := range k.Decls {
			a.checkDeclarator(&k.Decls[i])
		}
	case *IfStmt:
		a.checkCond(k.Cond)
		a.checkStmt(k.Then)
		if k.Else != nil {
			a.checkStmt(k.Else)
		}
	case *WhileStmt:
		a.checkCond(k.Cond)
		a.loopDepth++
		a.checkStmt(k.Body)
		a.loopDepth--
	case *DoWhileStmt:
		a.loopDepth++
		a.checkStmt(k.Body)
		a.loopDepth--
		a.checkCond(k.Cond)
	case *ForStmt:
		a.pushScope()
		if k.Init != nil {
			a.checkStmt(k.Init)
		}
		if k.Cond != nil {
			a.checkCond(k.Cond)
		}
		if k.Step != nil {
			a.checkExpr(k.Step)
		}
		a.loopDepth++
		a.checkStmt(k.Body)
		a.loopDepth--
		a.popScope()
	case *SwitchStmt:
		if k.Sub && a.switchDepth == 0 {
			a.error(stmt.Span.Pos, "`sub_switch` outside of a switch")
		}
		t := a.checkExpr(k.Cond)
		if !isInteger(t) {
			a.error(k.Cond.Span.Pos, "switch value must be an integer")
		}
		a.validateSwitchLabels(k.Body)
		a.switchDepth++
		a.checkStmt(k.Body)
		a.switchDepth--
	case *CaseStmt:
		if a.switchDepth == 0 {
			a.error(stmt.Span.Pos, "`case` outside of a switch")
		}
		if k.Lo != nil {
			a.checkExpr(k.Lo)
		}
		if k.Hi != nil {
			a.checkExpr(k.Hi)
		}
	case *DefaultStmt:
		if a.switchDepth == 0 {
			a.error(stmt.Span.Pos, "`default` outside of a switch")
		}
	case *SwitchStart:
		if a.switchDepth == 0 {
			a.error(stmt.Span.Pos, "`start` outside of a switch")
		}
	case *SwitchEnd:
		if a.switchDepth == 0 {
			a.error(stmt.Span.Pos, "`end` outside of a switch")
		}
	case *BreakStmt:
		if a.loopDepth == 0 && a.switchDepth == 0 {
			a.error(stmt.Span.Pos, "`break` outside of a loop or switch")
		}
	case *ReturnStmt:
		a.checkReturn(k.Value, stmt.Span.Pos)
	case *GotoStmt:
		found := false
		for _, sc := range a.labelScopes {
			if _, ok := sc[k.Label]; ok {
				found = true
				break
			}
		}
		if !found {
			a.error(stmt.Span.Pos, fmt.Sprintf("goto to undefined or out-of-scope label `%s`", k.Label))
		}
	case *TryStmt:
		a.labelScopes = append(a.labelScopes, directLabels(k.Body))
		a.pushScope()
		for _, s := range k.Body {
			a.checkStmt(s)
		}
		a.popScope()
		a.labelScopes = a.labelScopes[:len(a.labelScopes)-1]
		a.labelScopes = append(a.labelScopes, directLabels(k.Handler))
		a.pushScope()
		for _, s := range k.Handler {
			a.checkStmt(s)
		}
		a.popScope()
		a.labelScopes = a.labelScopes[:len(a.labelScopes)-1]
	case *ThrowStmt:
		// The thrown value is stored in I64 Fs->except_ch, so it must be an integer
		// (a bare `throw;` re-raises the current value).
		if k.Value != nil {
			t := a.checkExpr(k.Value)
			if !isInteger(t) {
				a.error(k.Value.Span.Pos, "`throw` value must be an integer")
			}
		}
	// Nested functions and classes are uncommon in HolyC. Check a nested function
	// body best-effort, and ignore nested class registration.
	case *FuncDef:
		a.checkFunction(k)
	case *ClassDef:
		// nothing
	}
}

func (a *analyzer) checkDeclarator(d *Declarator) {
	a.resolveType(d.Ty, d.Span.Pos, d.Span.File)
	if IsVoid(d.Ty) {
		a.error(d.Span.Pos, fmt.Sprintf("variable `%s` cannot have a void type", d.Name))
	}
	if d.Init != nil {
		a.checkInit(d.Init, d.Ty, d.Init.Span.Pos)
	}
	a.declare(d.Name, d.Ty, d.Span.Pos, d.IsPublic)
}

// checkInit checks an initialiser against its declared type. A brace InitList is
// matched element-by-element against an array's element type or a class's fields
// in layout order; any other expression is checked for assignability.
func (a *analyzer) checkInit(init *Expr, expected Type, pos source.Pos) {
	if di, ok := init.Kind.(*DesignatedInit); ok {
		a.checkDesignatedInit(init, di.Fields, expected, pos)
		return
	}
	il, ok := init.Kind.(*InitList)
	if !ok {
		it := a.checkExpr(init)
		a.checkAssignable(expected, it, pos)
		return
	}
	init.Ty = expected
	switch ex := expected.(type) {
	case *ArrayType:
		if ex.Size != nil {
			if n, ok := ex.Size.Kind.(*IntLit); ok && int64(len(il.Elems)) > n.Value {
				a.error(pos, fmt.Sprintf("too many initializers (%d) for an array of %d", len(il.Elems), n.Value))
			}
		}
		for _, it := range il.Elems {
			a.checkInit(it, ex.Elem, pos)
		}
	case *NamedType:
		fields := a.classFieldTypes(ex.Name)
		if len(il.Elems) > len(fields) {
			a.error(pos, fmt.Sprintf("too many initializers (%d) for `%s` (%d fields)", len(il.Elems), ex.Name, len(fields)))
		}
		for i, it := range il.Elems {
			if i >= len(fields) {
				break
			}
			a.checkInit(it, fields[i], pos)
		}
	default:
		a.error(pos, "an initializer list can only initialize an array, class, or union")
		for _, it := range il.Elems {
			a.checkExpr(it)
		}
	}
}

// checkDesignatedInit checks a designated initialiser {.field = value, ...} against
// its declared type. The target must be a class; each designator must name an
// existing field.
func (a *analyzer) checkDesignatedInit(init *Expr, items []FieldInit, expected Type, pos source.Pos) {
	init.Ty = expected
	n, ok := expected.(*NamedType)
	if !ok {
		a.error(pos, "a designated initializer can only initialize a class or union")
		for _, f := range items {
			a.checkExpr(f.Value)
		}
		return
	}
	for _, f := range items {
		if fty, ok := a.lookupField(n.Name, f.Name); ok {
			a.checkInit(f.Value, fty, f.Value.Span.Pos)
		} else {
			a.error(f.Value.Span.Pos, fmt.Sprintf("`%s` has no field `%s`", n.Name, f.Name))
			a.checkExpr(f.Value)
		}
	}
}

// funcPtrType is the function-pointer type of a named user function, for &Func.
func (a *analyzer) funcPtrType(name string) (Type, bool) {
	sig, ok := a.funcs[name]
	if !ok {
		return nil, false
	}
	return &FuncPtrType{Ret: sig.ret, Params: append([]Type(nil), sig.params...)}, true
}

// classFieldTypes is a class or union's field types in layout order: inherited
// (base) fields first, then the class's own.
func (a *analyzer) classFieldTypes(class string) []Type {
	var out []Type
	if def, ok := a.types[class]; ok {
		if def.base != "" {
			out = append(out, a.classFieldTypes(def.base)...)
		}
		for _, f := range def.fields {
			out = append(out, f.ty)
		}
	}
	return out
}

func (a *analyzer) checkCond(cond *Expr) {
	t := a.checkExpr(cond)
	if !isScalar(t) {
		a.error(cond.Span.Pos, "condition must be a scalar value")
	}
}

// validateSwitchLabels enforces the placement rules for the start:/end: switch
// sub-labels: at most one of each, start: before every case, end: after every case.
func (a *analyzer) validateSwitchLabels(body *Stmt) {
	blk, ok := body.Kind.(*BlockStmt)
	if !ok {
		return
	}
	stmts := blk.Stmts
	isCase := func(s *Stmt) bool {
		switch s.Kind.(type) {
		case *CaseStmt, *DefaultStmt:
			return true
		}
		return false
	}
	firstCase, lastCase := -1, -1
	for i, s := range stmts {
		if isCase(s) {
			if firstCase == -1 {
				firstCase = i
			}
			lastCase = i
		}
	}
	startPos, endPos := -1, -1
	for i, s := range stmts {
		switch s.Kind.(type) {
		case *SwitchStart:
			if startPos != -1 {
				a.error(s.Span.Pos, "duplicate `start:` in a switch")
			}
			startPos = i
		case *SwitchEnd:
			if endPos != -1 {
				a.error(s.Span.Pos, "duplicate `end:` in a switch")
			}
			endPos = i
		}
	}
	if startPos != -1 && firstCase != -1 && startPos > firstCase {
		a.error(stmts[startPos].Span.Pos, "`start:` must come before every `case`")
	}
	if endPos != -1 && lastCase != -1 && endPos < lastCase {
		a.error(stmts[endPos].Span.Pos, "`end:` must come after every `case`")
	}
}

func (a *analyzer) checkReturn(val *Expr, pos source.Pos) {
	if !a.inFunction {
		// A top-level return: just check the value if present.
		if val != nil {
			a.checkExpr(val)
		}
		return
	}
	if IsVoid(a.curRet) {
		if val != nil {
			a.checkExpr(val)
			a.error(pos, "returning a value from a void (U0/I0) function")
		}
		return
	}
	// Non-void return type.
	if val == nil {
		a.error(pos, "missing return value in non-void function")
		return
	}
	// A brace return (`return {1, 2};`) is checked against the aggregate return
	// type, like an initialiser.
	if isInitLike(val) {
		a.checkInit(val, a.curRet, val.Span.Pos)
	} else {
		vt := a.checkExpr(val)
		a.checkAssignable(a.curRet, vt, val.Span.Pos)
	}
}

// ---- expressions: returns the inferred type ----

// checkExpr infers an expression's type and records it on the node.
func (a *analyzer) checkExpr(expr *Expr) Type {
	t := a.infer(expr)
	expr.Ty = t
	return t
}

func (a *analyzer) infer(expr *Expr) Type {
	switch k := expr.Kind.(type) {
	case *IntLit, *CharLit:
		return PrimTypeI64
	case *FloatLit:
		return PrimTypeF64
	case *StrLit:
		return &PtrType{Elem: PrimTypeU8}
	case *LastClassExpr:
		// `lastclass` default arg: a class-name string, resolved per call site.
		return &PtrType{Elem: PrimTypeU8}
	case *Ident:
		return a.checkIdent(k.Name, expr.Span)
	case *UnaryExpr:
		return a.checkUnary(k.Op, k.Expr)
	case *PostfixExpr:
		t := a.checkExpr(k.Expr)
		if !a.isLvalue(k.Expr) {
			a.error(k.Expr.Span.Pos, "operand of `++`/`--` must be an lvalue")
		}
		return t
	case *BinaryExpr:
		return a.checkBinary(k.Op, k.Lhs, k.Rhs)
	case *AssignExpr:
		return a.checkAssign(k.Op, k.Target, k.Value)
	case *CallExpr:
		return a.checkCall(k.Callee, k.Args)
	case *IndexExpr:
		return a.checkIndex(k.Base, k.Index)
	case *MemberExpr:
		return a.checkMember(k.Base, k.Field, k.Arrow, expr.Span.Pos)
	case *CastExpr:
		a.resolveType(k.Ty, k.Expr.Span.Pos, k.Expr.Span.File)
		a.checkExpr(k.Expr)
		return k.Ty
	case *SizeofExpr:
		if k.Type != nil {
			a.resolveType(k.Type, expr.Span.Pos, expr.Span.File)
		} else if k.Expr != nil {
			// Type-check the operand so its static type is recorded; the size is
			// read from that type later.
			a.checkExpr(k.Expr)
		}
		return PrimTypeU64
	case *OffsetExpr:
		a.checkOffset(k.Class, k.Path, expr.Span.Pos)
		return PrimTypeI64
	case *InitList:
		for _, it := range k.Elems {
			a.checkExpr(it)
		}
		a.error(expr.Span.Pos, "an initializer list is only valid as a variable initializer")
		return PrimTypeI64
	case *DesignatedInit:
		for _, f := range k.Fields {
			a.checkExpr(f.Value)
		}
		a.error(expr.Span.Pos, "a designated initializer is only valid as a variable initializer")
		return PrimTypeI64
	case *CommaExpr:
		var last Type = PrimTypeI64
		for _, it := range k.Exprs {
			last = a.checkExpr(it)
		}
		return last
	default:
		return PrimTypeI64
	}
}

func (a *analyzer) checkIdent(name string, span source.Span) Type {
	if t := a.lookupVar(name); t != nil {
		// If the name resolves to a global not shadowed by a local, enforce
		// file-scoped visibility like a function or type reference.
		shadowed := false
		for i := 1; i < len(a.scopes); i++ {
			if _, ok := a.scopes[i][name]; ok {
				shadowed = true
				break
			}
		}
		if !shadowed {
			if df, ok := a.globalFiles[name]; ok {
				a.checkVisibility(a.globalIsPublic[name], df, span.File, name, span.Pos)
			}
		}
		return t
	}
	// A bare function name acts like a call in HolyC, so give it the return type.
	if sig, ok := a.funcs[name]; ok {
		return sig.ret
	}
	// argc/argv at the top level (no enclosing function) are the command line.
	if !a.inFunction {
		switch name {
		case "argc":
			return PrimTypeI64
		case "argv":
			return &PtrType{Elem: &PtrType{Elem: PrimTypeU8}}
		}
	}
	a.error(span.Pos, fmt.Sprintf("use of undeclared identifier `%s`", name))
	return PrimTypeI64
}

func (a *analyzer) checkUnary(op UnOp, inner *Expr) Type {
	t := a.checkExpr(inner)
	switch op {
	case UnOpNeg, UnOpPos:
		if !isArithmetic(t) {
			a.error(inner.Span.Pos, "operand must be a number")
			return PrimTypeI64
		}
		if t == PrimTypeF64 {
			return PrimTypeF64
		}
		return PrimTypeI64
	case UnOpNot:
		if !isScalar(t) {
			a.error(inner.Span.Pos, "operand of `!` must be scalar")
		}
		return PrimTypeI64
	case UnOpBitNot:
		if !isInteger(t) {
			a.error(inner.Span.Pos, "operand of `~` must be an integer")
		}
		return PrimTypeI64
	case UnOpDeref:
		switch d := decay(t).(type) {
		case *PtrType:
			return d.Elem
		case *FuncPtrType:
			// Dereferencing a function pointer yields the same function pointer: the
			// function "lvalue" decays straight back, so *fp, **fp, … all stay
			// callable. This makes the explicit-deref call form (*fp)(x) work like
			// fp(x).
			return d
		}
		a.error(inner.Span.Pos, "cannot dereference a non-pointer")
		return PrimTypeI64
	case UnOpAddrOf:
		// &Func is a function pointer: a function is addressable though not an
		// lvalue. A local variable shadows a function of the same name.
		if id, ok := inner.Kind.(*Ident); ok && a.lookupVar(id.Name) == nil {
			if fp, ok := a.funcPtrType(id.Name); ok {
				inner.Ty = fp
				return fp
			}
		}
		if !a.isLvalue(inner) {
			a.error(inner.Span.Pos, "cannot take the address of a non-lvalue")
		}
		return &PtrType{Elem: t}
	default: // UnOpPreInc, UnOpPreDec
		if !a.isLvalue(inner) {
			a.error(inner.Span.Pos, "operand of `++`/`--` must be an lvalue")
		}
		return t
	}
}

func (a *analyzer) checkBinary(op BinOp, lhs, rhs *Expr) Type {
	lt := decay(a.checkExpr(lhs))
	rt := decay(a.checkExpr(rhs))
	switch op {
	case BinOpAdd, BinOpSub, BinOpMul, BinOpDiv, BinOpMod:
		if !isScalar(lt) || !isScalar(rt) {
			a.error(lhs.Span.Pos, "arithmetic requires numeric or pointer operands")
			return PrimTypeI64
		}
		// Pointer minus pointer yields an integer offset.
		if op == BinOpSub && isPointer(lt) && isPointer(rt) {
			return PrimTypeI64
		}
		return arithResult(lt, rt)
	case BinOpEq, BinOpNe, BinOpLt, BinOpGt, BinOpLe, BinOpGe, BinOpAnd, BinOpOr, BinOpLogXor:
		if !isScalar(lt) || !isScalar(rt) {
			a.error(lhs.Span.Pos, "comparison requires scalar operands")
		}
		return PrimTypeI64
	case BinOpPow:
		// HolyC `` ` `` exponentiation: any scalar base/exponent, F64 result.
		if !isScalar(lt) || !isScalar(rt) {
			a.error(lhs.Span.Pos, "`` ` `` (exponentiation) requires numeric operands")
		}
		return PrimTypeF64
	default: // BinOpBitAnd, BinOpBitOr, BinOpBitXor, BinOpShl, BinOpShr
		if !isInteger(lt) || !isInteger(rt) {
			a.error(lhs.Span.Pos, "bitwise/shift operators require integer operands")
		}
		return PrimTypeI64
	}
}

func (a *analyzer) checkAssign(_ AssignOp, target, value *Expr) Type {
	tt := a.checkExpr(target)
	vt := a.checkExpr(value)
	if !a.isLvalue(target) {
		a.error(target.Span.Pos, "left-hand side of assignment is not an lvalue")
	}
	a.checkAssignable(tt, vt, value.Span.Pos)
	return tt
}

// checkVisibility enforces file-scoped visibility. A non-public symbol may be
// referenced only from within its own directory; a public symbol is visible
// everywhere; same-file/same-directory and generated-code references are allowed.
func (a *analyzer) checkVisibility(isPublic bool, defFile, refFile int, name string, pos source.Pos) {
	if isPublic || defFile == refFile || a.inGenerated || refFile == GeneratedFile {
		return
	}
	file := "another file"
	if f, ok := a.fileAt(defFile); ok {
		file = f.String()
	}
	a.error(pos, fmt.Sprintf("`%s` is not `public`; it is private to the file `%s`", name, file))
}

func (a *analyzer) fileAt(i int) (source.Fileinfo, bool) {
	if i >= 0 && i < len(a.files) {
		return a.files[i], true
	}
	return source.Fileinfo{}, false
}

func (a *analyzer) checkCall(callee *Expr, args Exprs) Type {
	argc := len(args)
	// A nil entry is a skipped argument (`F(,x)`): it has no expression to check.
	argTypes := make([]Type, argc)
	for i, arg := range args {
		if arg == nil {
			continue
		}
		argTypes[i] = a.checkExpr(arg)
	}
	// A direct call to a named function or builtin, unless a local variable of the
	// same name shadows it.
	if id, ok := callee.Kind.(*Ident); ok && a.lookupVar(id.Name) == nil {
		sig, ok := a.funcs[id.Name]
		if !ok {
			a.error(callee.Span.Pos, fmt.Sprintf("call to undeclared function `%s`", id.Name))
			return PrimTypeI64
		}
		a.checkVisibility(sig.isPublic, sig.file, callee.Span.File, id.Name, callee.Span.Pos)
		if !sig.varargs && argc > sig.total {
			a.error(callee.Span.Pos, fmt.Sprintf("function `%s` expects at most %d argument(s), got %d", id.Name, sig.total, argc))
		}
		// Per-position: a supplied argument is type-checked against its parameter; a
		// skipped (`F(,x)`) or omitted-trailing position must have a default. This
		// makes defaults usable in any position (HolyC), not just trailing ones.
		for i := 0; i < sig.total; i++ {
			supplied := i < argc && args[i] != nil
			if supplied {
				a.checkArg(sig.params[i], argTypes[i], i, args[i].Span.Pos)
				continue
			}
			if i >= len(sig.hasDefault) || !sig.hasDefault[i] {
				a.error(callee.Span.Pos, fmt.Sprintf("function `%s` is missing a value for argument %d, which has no default", id.Name, i+1))
			}
		}
		return sig.ret
	}
	// Otherwise the callee is a value that must be a function pointer. Function
	// pointers have no default arguments, so a skipped slot is an error.
	if fp, ok := decay(a.checkExpr(callee)).(*FuncPtrType); ok {
		if argc != len(fp.Params) {
			a.error(callee.Span.Pos, fmt.Sprintf("function pointer expects %d argument(s), got %d", len(fp.Params), argc))
		}
		for i, pty := range fp.Params {
			if i >= argc {
				break
			}
			if args[i] == nil {
				a.error(callee.Span.Pos, "a skipped argument is only allowed when calling a named function with a default for that parameter")
				continue
			}
			a.checkArg(pty, argTypes[i], i, args[i].Span.Pos)
		}
		return fp.Ret
	}
	a.error(callee.Span.Pos, "called value is not a function")
	return PrimTypeI64
}

// checkArg checks that argument idx (0-based) is type-compatible with its
// parameter. Only genuine aggregate mismatches are flagged; scalar and pointer
// arguments stay permissive.
func (a *analyzer) checkArg(param, arg Type, idx int, pos source.Pos) {
	p := decay(param)
	ar := decay(arg)
	if typesCompatible(p, ar) {
		return
	}
	n := idx + 1
	pn, pNamed := namedName(p)
	an, aNamed := namedName(ar)
	switch {
	case pNamed && aNamed:
		a.error(pos, fmt.Sprintf("argument %d: cannot pass `%s` to a parameter of type `%s`", n, an, pn))
	case pNamed:
		a.error(pos, fmt.Sprintf("argument %d: cannot pass a scalar to the class parameter `%s`", n, pn))
	case aNamed:
		a.error(pos, fmt.Sprintf("argument %d: cannot pass class type `%s` to a scalar parameter", n, an))
	}
}

func (a *analyzer) checkIndex(base, index *Expr) Type {
	bt := decay(a.checkExpr(base))
	it := a.checkExpr(index)
	if !isInteger(it) {
		a.error(index.Span.Pos, "array index must be an integer")
	}
	if p, ok := bt.(*PtrType); ok {
		return p.Elem
	}
	a.error(base.Span.Pos, "cannot index a non-pointer value")
	return PrimTypeI64
}

func (a *analyzer) checkMember(base *Expr, field string, arrow bool, pos source.Pos) Type {
	bt := a.checkExpr(base)
	var className string
	haveClass := false
	if arrow {
		if p, ok := decay(bt).(*PtrType); ok {
			if n, ok := p.Elem.(*NamedType); ok {
				className, haveClass = n.Name, true
			} else {
				a.error(pos, "`->` requires a pointer to a class or union")
			}
		} else {
			a.error(pos, "`->` requires a pointer to a class or union")
		}
	} else {
		switch t := bt.(type) {
		case *NamedType:
			className, haveClass = t.Name, true
		case *PtrType:
			a.error(pos, "use `->` to access a member through a pointer")
		default:
			a.error(pos, "`.` requires a class or union value")
		}
	}
	if !haveClass {
		return PrimTypeI64
	}
	if ty, ok := a.lookupField(className, field); ok {
		return ty
	}
	a.error(pos, fmt.Sprintf("no field `%s` on type `%s`", field, className))
	return PrimTypeI64
}

// lookupField finds a field by name in a class or union, searching anonymous
// embedded unions and base classes.
func (a *analyzer) lookupField(class, field string) (Type, bool) {
	def, ok := a.types[class]
	if !ok {
		return nil, false
	}
	for _, f := range def.fields {
		if f.name == field {
			return f.ty, true
		}
	}
	// A member promoted from an anonymous embedded union.
	for _, f := range def.fields {
		if isAnonField(f.name) {
			if inner, ok := f.ty.(*NamedType); ok {
				if t, ok := a.lookupField(inner.Name, field); ok {
					return t, true
				}
			}
		}
	}
	// A field inherited from a base class.
	if def.base != "" {
		return a.lookupField(def.base, field)
	}
	return nil, false
}

// checkOffset validates an offset(Class.field...) operand: the class must exist
// and each member along the path must resolve, descending into nested classes.
func (a *analyzer) checkOffset(class string, path []string, pos source.Pos) {
	if _, ok := a.types[class]; !ok {
		a.error(pos, fmt.Sprintf("`%s` is not a known class or union", class))
		return
	}
	current := class
	for i, field := range path {
		ty, ok := a.lookupField(current, field)
		if !ok {
			a.error(pos, fmt.Sprintf("no field `%s` on type `%s`", field, current))
			return
		}
		if i+1 < len(path) {
			if n, ok := ty.(*NamedType); ok {
				current = n.Name
			} else {
				a.error(pos, fmt.Sprintf("`%s.%s` is not a class, so `offset` cannot descend into it", current, field))
				return
			}
		}
	}
}

func (a *analyzer) isLvalue(expr *Expr) bool {
	switch k := expr.Kind.(type) {
	case *Ident:
		return a.lookupVar(k.Name) != nil
	// p->x is always an lvalue. a.x is one only if a is.
	case *MemberExpr:
		return k.Arrow || a.isLvalue(k.Base)
	case *IndexExpr:
		return true
	case *UnaryExpr:
		return k.Op == UnOpDeref
	default:
		return false
	}
}

// ---- free helpers ----

// typesCompatible reports whether two types are assignable across each other.
// Aggregates are nominal (a class/union matches only the same named type);
// pointers/arrays/funcptrs compare component-wise (so `[3]` matches `[1+2]`). It
// reuses the structural type equality from the mono pass over decayed types.
func typesCompatible(a, b Type) bool {
	return typeEqual(decay(a), decay(b))
}

// namedName returns a named type's name, or false if t is not a *NamedType.
func namedName(t Type) (string, bool) {
	if n, ok := t.(*NamedType); ok {
		return n.Name, true
	}
	return "", false
}

// checkAssignable reports an error if a value of type from may not be assigned to a
// slot of type to. Permissive for scalars; strict only about aggregate mismatches.
func (a *analyzer) checkAssignable(to, from Type, pos source.Pos) {
	td := decay(to)
	fd := decay(from)
	if typesCompatible(td, fd) {
		return
	}
	tn, tNamed := namedName(td)
	fn, fNamed := namedName(fd)
	switch {
	case tNamed && fNamed:
		a.error(pos, fmt.Sprintf("cannot assign `%s` to `%s`", fn, tn))
	case tNamed:
		a.error(pos, fmt.Sprintf("cannot assign a scalar to class type `%s`", tn))
	case fNamed:
		a.error(pos, fmt.Sprintf("cannot assign class type `%s` to a scalar", fn))
	}
}

// isInitLike reports whether an expression is a brace initializer (an init list or
// a designated initializer), which a return checks like an initialiser.
func isInitLike(e *Expr) bool {
	switch e.Kind.(type) {
	case *InitList, *DesignatedInit:
		return true
	}
	return false
}

// isAnonField reports whether a field name is the generated placeholder for an
// anonymous embedded union, whose members are promoted into the enclosing class.
func isAnonField(name string) bool { return strings.HasPrefix(name, "$anon") }

// directLabels is the set of labels declared directly in a statement list (one
// level deep, not inside nested blocks). A goto can target these from anywhere
// within the block or a nested block.
func directLabels(stmts Stmts) map[string]struct{} {
	out := map[string]struct{}{}
	for _, s := range stmts {
		if l, ok := s.Kind.(*LabelStmt); ok {
			out[l.Name] = struct{}{}
		}
	}
	return out
}
