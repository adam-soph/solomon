// AST → SSA IR lowering — the final front-end step.
//
// Consumes the typed, laid-out ast.Program (so e.Ty is populated and the Layouts
// are available) and produces an ir.Program in SSA form. SSA is built on the fly
// during the AST walk using the Braun et al. ("Simple and Efficient Construction
// of Static Single Assignment Form", CC 2013) read/write-variable algorithm with
// sealed/unsealed blocks, so no dominance-frontier computation is needed.
//
// Memory model (GCC's is_gimple_reg split): a scalar local whose address is never
// taken becomes an SSA variable; every other local (address-taken, aggregate,
// array) gets a frame slot and is reached through Load/Store. A per-function
// pre-pass collects the address-taken names.
//
// Everything semantically subtle is decided here, once, from e.Ty: narrow-int
// promote-then-truncate, signedness of >>/ / /% / relationals, float<->int
// conversion, pointer-arithmetic scaling, and store/arg/return coercion. The IR
// then carries those decisions explicitly so the interpreter and both backends
// cannot drift.

package hcc

import (
	"fmt"
	"math"
	"os"
	"strings"

	"github.com/adam-soph/solomon/hcc/ast"
	"github.com/adam-soph/solomon/hcc/ir"
	"github.com/adam-soph/solomon/hcc/source"
)

// excFrameSize is the size of an on-stack exception frame slot:
// { prev, saved_sp, saved_fp, landing_pad } (4×8).
const excFrameSize = 32

// LowerError is a failure while lowering the AST to SSA IR — a
// deliberately-unsupported construct or an inconsistency the earlier passes
// should have caught. It carries a source position when one is available; the
// zero Pos (0:0) means none, since real positions are 1-based.
type LowerError struct {
	Message string
	Pos     source.Pos
}

// NewLowerError builds a lowering error with an optional position; pass the zero
// source.Pos when there is none.
func NewLowerError(message string, pos source.Pos) *LowerError {
	return &LowerError{Message: message, Pos: pos}
}

// lowerErrAt builds a lowering error located at a specific source position.
func lowerErrAt(pos source.Pos, message string) *LowerError {
	return &LowerError{Message: message, Pos: pos}
}

func (e *LowerError) Error() string {
	if e.Pos != (source.Pos{}) {
		return fmt.Sprintf("lowering error at %s: %s", e.Pos, e.Message)
	}
	return "lowering error: " + e.Message
}

// Lower turns a typed, laid-out ast.Program into an optimized SSA ir.Program: it
// builds raw IR (NewLowerer + LowerProgram) and then runs the IR optimization
// pipeline in place. The pass order follows ir/README.md.
func Lower(program *ast.Program) (*ir.Program, error) {
	p, err := newLowerer(program).lower()
	if err != nil {
		return nil, err
	}

	ir.PruneUnreachable(p) // drop functions @entry can't reach (most of the always-resident prelude) before optimizing them
	ir.Simplify(p)         // constant folding, algebraic identities, strength reduction, trivial-phi elim
	ir.Inline(p)           // inline small, non-recursive, directly-called callees
	ir.PruneUnreachable(p) // collect functions left unreachable once inlining removed their last callsite
	ir.CSE(p)              // value-numbering, copy/cast propagation, redundant-load elimination
	ir.LICM(p)             // hoist loop-invariant computation out of loops
	ir.IVSR(p)             // induction-variable strength reduction (pointer-stride mul → add)
	ir.RecognizeIdioms(p)  // loop-idiom recognition (e.g. Kernighan popcount → UnPopcount)
	ir.DCE(p)              // sweep pure instructions/phis left dead by the passes above
	// ExpandPopcount is deliberately not run here: it lowers UnPopcount to a portable
	// SWAR sequence for backends without a popcount instruction, so it is a per-backend
	// (x86) lowering. The oracle and popcount-capable backends consume UnPopcount directly.

	if diags := ir.Verify(p); len(diags) > 0 {
		return nil, fmt.Errorf("internal error: lowered IR failed verification: %v", diags)
	}
	return p, nil
}

// lowerer turns a typed, laid-out ast.Program into raw (unoptimized) SSA IR. It
// mirrors Parser: build one with NewLowerer and drive it with LowerProgram; the
// top-level Lower function then runs the IR optimizer pipeline over the result.
//
// It holds the cross-function context that every per-function lowering reads — the
// layout table, function signatures, and the global/string tables — and accumulates
// the lowered functions and globals as it goes.
type lowerer struct {
	program *ast.Program
	layouts *ast.Layouts

	sigs       map[string]*fnSig     // call-relevant signature of each function
	defined    map[string]struct{}   // functions with a body (not just a prototype)
	globals    map[string]globalInfo // every global variable, by name
	promotable map[string]struct{}   // top-level scalars promoted to @entry SSA locals
	strings    *stringInterner       // interned string literals

	outGlobals []ir.Global // global table, in declaration order
	funcs      []ir.Func   // lowered functions
}

// newLowerer builds a lowerer for program; the lowering itself happens in
// LowerProgram.
//
// Precondition: sema has run (every Expr is type-annotated) and the layout pass has
// run, so program.Layouts is populated. A nil Layouts is treated as empty.
func newLowerer(program *ast.Program) *lowerer {
	layouts := program.Layouts
	if layouts == nil {
		layouts = ast.EmptyLayouts()
	}
	return &lowerer{
		program:    program,
		layouts:    layouts,
		sigs:       map[string]*fnSig{},
		defined:    map[string]struct{}{},
		globals:    map[string]globalInfo{},
		promotable: map[string]struct{}{},
		strings:    &stringInterner{},
	}
}

// lower lowers the whole program to raw (unoptimized) SSA IR.
func (l *lowerer) lower() (*ir.Program, error) {
	l.collectSigs()
	l.registerGlobals()
	l.findPromotable()
	l.lowerFunctions()
	return &ir.Program{
		Funcs:   l.funcs,
		Globals: l.outGlobals,
		Strings: l.strings.table,
		Layouts: l.layouts,
	}, nil
}

// collectSigs records every top-level function's call signature and which functions
// have a body.
func (l *lowerer) collectSigs() {
	for _, item := range l.program.Items {
		f, ok := item.Kind.(*ast.FuncDef)
		if !ok {
			continue
		}
		params := make([]ast.Type, len(f.Params))
		paramNames := make([]string, len(f.Params))
		defaults := make([]*ast.Expr, len(f.Params))
		for i, p := range f.Params {
			params[i] = p.Ty
			paramNames[i] = p.Name
			defaults[i] = p.Default
		}
		l.sigs[f.Name] = &fnSig{
			params:     params,
			paramNames: paramNames,
			defaults:   defaults,
			ret:        f.Ret,
			varargs:    f.Varargs,
		}
		if f.Body != nil {
			l.defined[f.Name] = struct{}{}
		}
	}
}

// addGlobal appends one global to the table and records it by name.
func (l *lowerer) addGlobal(name string, ty ast.Type, public bool, size, align uint32) {
	gid := ir.GlobalId(len(l.outGlobals))
	l.outGlobals = append(l.outGlobals, ir.Global{Name: name, Size: size, Align: align, IsPublic: public})
	l.globals[name] = globalInfo{gid: gid, ty: ty}
}

// registerGlobals builds the global table: declared globals in order, the
// sema-injected Fs exception context, and the implicit command-line/environment
// globals (each only when the program actually uses it).
func (l *lowerer) registerGlobals() {
	for _, item := range l.program.Items {
		if vd, ok := item.Kind.(*ast.VarDecl); ok {
			for _, d := range vd.Decls {
				l.addGlobal(d.Name, d.Ty, d.IsPublic,
					maxU32(uint32(l.layouts.SizeOf(d.Ty)), 1),
					maxU32(uint32(l.layouts.AlignOf(d.Ty)), 1))
			}
		}
	}

	// The sema-injected Fs (KTask *) holds the per-task exception state.
	// (The prelude type is KTask in this port, not CTask.)
	if _, ok := l.layouts.Get("KTask"); ok {
		if _, exists := l.globals["Fs"]; !exists {
			fsTy := ast.Type(&ast.PtrType{Elem: &ast.NamedType{Name: "KTask"}})
			l.addGlobal("Fs", fsTy, true, 8, 8)
		}
	}

	// The command line / environment implicit globals, each registered only when used.
	u8pp := func() ast.Type { return &ast.PtrType{Elem: &ast.PtrType{Elem: ast.PrimTypeU8}} }
	cmdline := l.program.UsesCommandLine([]string{"argc", "argv"})
	env := l.program.UsesIdent([]string{"envp"})
	implicit := []struct {
		name string
		ty   ast.Type
		used bool
	}{
		{"argc", ast.PrimTypeI64, cmdline},
		{"argv", u8pp(), cmdline},
		{"envp", u8pp(), env},
	}
	for _, im := range implicit {
		if im.used {
			if _, exists := l.globals[im.name]; !exists {
				l.addGlobal(im.name, im.ty, true, 8, 8)
			}
		}
	}
}

// findPromotable records the top-level scalars that can become @entry SSA locals
// instead of globals: a non-public scalar global whose address is never taken and
// that no function reads.
func (l *lowerer) findPromotable() {
	addrTakenProg := map[string]struct{}{}
	for _, item := range l.program.Items {
		if f, ok := item.Kind.(*ast.FuncDef); ok {
			if f.Body != nil {
				localTaken := map[string]struct{}{}
				for _, s := range f.Body {
					collectAddrTaken(s, localTaken)
				}
				for name := range localTaken {
					if !f.Declares(name) {
						addrTakenProg[name] = struct{}{}
					}
				}
			}
			continue
		}
		collectAddrTaken(item, addrTakenProg)
	}
	for _, item := range l.program.Items {
		if vd, ok := item.Kind.(*ast.VarDecl); ok {
			for _, d := range vd.Decls {
				if _, isScalar := scalarIRTy(d.Ty); isScalar && !d.IsPublic {
					if _, taken := addrTakenProg[d.Name]; !taken {
						if !l.program.GlobalUsedInFunctions(d.Name) {
							l.promotable[d.Name] = struct{}{}
						}
					}
				}
			}
		}
	}
}

// lowerFunctions lowers every defined function plus the synthesised @entry, in
// declaration order.
func (l *lowerer) lowerFunctions() {
	for _, item := range l.program.Items {
		if f, ok := item.Kind.(*ast.FuncDef); ok && f.Body != nil {
			l.lowerOne(f, false)
		}
	}

	// Synthesise @entry from the top-level code.
	var top ast.Stmts
	for _, s := range l.program.Items {
		switch s.Kind.(type) {
		case *ast.FuncDef, *ast.ClassDef, *ast.IncludeStmt, *ast.EmptyStmt:
			// not top-level executable code
		default:
			top = append(top, s)
		}
	}
	l.lowerOne(&ast.FuncDef{Ret: ast.PrimTypeI64, Name: ir.ENTRY, Body: top}, true)
}

// lowerOne lowers a single function (or @entry) and appends it. A not-yet-lowerable
// function is skipped (debug-logged), not fatal.
func (l *lowerer) lowerOne(f *ast.FuncDef, isEntry bool) {
	lw := newFnLowerer(l, f, isEntry)
	irf, err := lw.lowerFunc(f, f.Body)
	if err != nil {
		if le, ok := err.(*LowerError); ok {
			debugSkip(f.Name, le)
		}
		return
	}
	l.funcs = append(l.funcs, irf)
}

func debugSkip(name string, err *LowerError) {
	if os.Getenv("IR_LOWER_DEBUG") != "" {
		fmt.Fprintf(os.Stderr, "LOWER-SKIP %s: %v\n", name, err)
	}
}

func maxU32(a, b uint32) uint32 {
	if a > b {
		return a
	}
	return b
}

// stringInterner interns string literals to stable StrIds, deduplicating bytes.
type stringInterner struct {
	table [][]byte
	ids   map[string]ir.StrId
}

func (si *stringInterner) intern(s string) ir.StrId {
	bytes := make([]byte, len(s)+1)
	copy(bytes, s)
	key := string(bytes)
	if id, ok := si.ids[key]; ok {
		return id
	}
	id := ir.StrId(len(si.table))
	if si.ids == nil {
		si.ids = map[string]ir.StrId{}
	}
	si.ids[key] = id
	si.table = append(si.table, bytes)
	return id
}

// fnSig is a function's call-relevant signature.
type fnSig struct {
	params     []ast.Type
	paramNames []string    // "" = unnamed
	defaults   []*ast.Expr // nil = no default
	ret        ast.Type
	varargs    bool
}

type globalInfo struct {
	gid ir.GlobalId
	ty  ast.Type
}

// varID is a variable's identity, independent of its (possibly shadowed) name.
type varID = uint32

// placeKind tags where a variable lives: an SSA value or a frame slot.
type placeKind int

const (
	placeSsa placeKind = iota
	placeMem
)

type place struct {
	kind placeKind
	ssa  varID
	mem  ir.SlotId
}

// varInfo is per-variable lowering info.
type varInfo struct {
	ty    ast.Type
	place place
}

// lvalueKind tags an lvalue resolved for read/modify/write.
type lvalueKind int

const (
	lvSsa lvalueKind = iota
	lvMem
)

type lvalue struct {
	kind lvalueKind
	id   varID    // lvSsa
	addr ir.Val   // lvMem
	ast_ ast.Type // pointee/variable AST type
}

type varBlock struct {
	v varID
	b ir.BlockId
}

type incompletePhi struct {
	v   varID
	phi ir.Vreg
}

type breakTarget struct {
	block ir.BlockId
	depth int
}

type fnLowerer struct {
	layouts    *ast.Layouts
	sigs       map[string]*fnSig
	defined    map[string]struct{}
	globals    map[string]globalInfo
	strings    *stringInterner
	isEntry    bool
	promotable map[string]struct{}
	forceMem   bool
	retTy      ast.Type
	addrTaken  map[string]struct{}

	blocks     []ir.Block
	sealed     []bool
	preds      [][]ir.BlockId
	incomplete [][]incompletePhi
	currentDef map[varBlock]ir.Val
	varTy      []ir.Ty
	slots      []ir.SlotInfo

	scopes   []map[string]varInfo
	nextVreg uint32
	nextVar  uint32

	cur           ir.BlockId
	curTerminated bool
	breakTargets  []breakTarget
	labels        map[string]ir.BlockId
	labelTryDepth map[string]int
	tryDepth      int
}

// newFnLowerer builds the per-function SSA builder for f, reading the shared
// context (layouts, signatures, globals, strings, promotables) from l.
func newFnLowerer(l *lowerer, f *ast.FuncDef, isEntry bool) *fnLowerer {
	addrTaken := map[string]struct{}{}
	forceMem := false
	if f.Body != nil {
		for _, s := range f.Body {
			collectAddrTaken(s, addrTaken)
		}
		forceMem = f.Body.UsesFsOrExceptions()
	}
	return &fnLowerer{
		layouts:       l.layouts,
		sigs:          l.sigs,
		defined:       l.defined,
		globals:       l.globals,
		strings:       l.strings,
		isEntry:       isEntry,
		promotable:    l.promotable,
		forceMem:      forceMem,
		retTy:         f.Ret,
		addrTaken:     addrTaken,
		currentDef:    map[varBlock]ir.Val{},
		scopes:        []map[string]varInfo{{}},
		labels:        map[string]ir.BlockId{},
		labelTryDepth: map[string]int{},
	}
}

func (lw *fnLowerer) lowerFunc(f *ast.FuncDef, body ast.Stmts) (ir.Func, error) {
	entry := lw.newBlock()
	lw.sealBlock(entry)
	lw.cur = entry

	var params []ir.Param

	// A by-value aggregate return is delivered through a hidden leading $sret pointer.
	if retOf(f.Ret, lw.layouts).Kind == ir.RetAgg {
		vreg := lw.freshVreg()
		params = append(params, ir.Param{Ty: ir.IntArg(ir.TyPtr), Vreg: vreg, Name: "$sret"})
		id := lw.bindSSA("$sret", &ast.PtrType{Elem: ast.PrimTypeU0})
		lw.writeVariable(id, entry, ir.RegVal(vreg))
	}

	for _, p := range f.Params {
		name := p.Name
		// An array parameter decays to a pointer to its data (by reference).
		if _, isArr := p.Ty.(*ast.ArrayType); isArr {
			vreg := lw.freshVreg()
			params = append(params, ir.Param{Ty: ir.IntArg(ir.TyPtr), Vreg: vreg, Name: name})
			if name != "" {
				id := lw.allocVar(ir.TyPtr)
				lw.bindVar(name, p.Ty, place{kind: placeSsa, ssa: id})
				lw.writeVariable(id, entry, ir.RegVal(vreg))
			}
			continue
		}
		// A class/union parameter is passed by value, carried by address.
		if ast.IsAggregate(p.Ty) {
			size := uint32(lw.layouts.SizeOf(p.Ty))
			align := uint32(lw.layouts.AlignOf(p.Ty))
			vreg := lw.freshVreg()
			params = append(params, ir.Param{Ty: ir.AggAddrArg(size, align), Vreg: vreg, Name: name})
			if name != "" {
				slot := lw.addSlot(size, align, ir.SlotKindParam, name)
				dst := lw.slotAddr(slot, 0)
				lw.emit(&ir.MemCpy{Dst: dst, Src: ir.RegVal(vreg), Len: size})
				lw.bindVar(name, p.Ty, place{kind: placeMem, mem: slot})
			}
			continue
		}

		pty, ok := scalarIRTy(p.Ty)
		if !ok {
			return ir.Func{}, lowerErrAt(p.Span.Pos, "non-scalar parameter not lowered")
		}
		vreg := lw.freshVreg()
		var aty ir.ArgTy
		if pty.IsFloat() {
			aty = ir.FloatArg()
		} else {
			aty = ir.IntArg(pty)
		}
		params = append(params, ir.Param{Ty: aty, Vreg: vreg, Name: name})
		if name != "" {
			if _, taken := lw.addrTaken[name]; lw.forceMem || taken {
				slot := lw.addSlot(pty.Size(), pty.Size(), ir.SlotKindParam, name)
				addr := lw.slotAddr(slot, 0)
				lw.emit(&ir.Store{Ty: pty, Addr: addr, Val: ir.RegVal(vreg)})
				lw.bindVar(name, p.Ty, place{kind: placeMem, mem: slot})
			} else {
				id := lw.bindSSA(name, p.Ty)
				lw.writeVariable(id, entry, ir.RegVal(vreg))
			}
		}
	}

	// A variadic function receives hidden trailing argc/argv params.
	if f.Varargs {
		vc := lw.freshVreg()
		params = append(params, ir.Param{Ty: ir.IntArg(ir.TyI64), Vreg: vc, Name: "argc"})
		vcID := lw.bindSSA("argc", ast.PrimTypeI64)
		lw.writeVariable(vcID, entry, ir.RegVal(vc))

		vv := lw.freshVreg()
		params = append(params, ir.Param{Ty: ir.IntArg(ir.TyPtr), Vreg: vv, Name: "argv"})
		vvID := lw.bindSSA("argv", &ast.PtrType{Elem: ast.PrimTypeI64})
		lw.writeVariable(vvID, entry, ir.RegVal(vv))
	}

	for _, s := range body {
		if err := lw.lowerStmt(s); err != nil {
			return ir.Func{}, err
		}
	}
	if !lw.curTerminated {
		if lw.isEntry {
			lw.emitAtexitRun()
		}
		lw.terminate(lw.defaultRet())
	}
	for _, b := range lw.labels {
		if !lw.sealed[b] {
			lw.sealBlock(b)
		}
	}

	slots := lw.slots
	lw.slots = nil
	blocks := lw.blocks
	lw.blocks = nil
	return ir.Func{
		Name:    f.Name,
		Ret:     retOf(f.Ret, lw.layouts),
		Params:  params,
		Varargs: f.Varargs,
		Slots:   slots,
		Blocks:  blocks,
		Entry:   entry,
		NVregs:  lw.nextVreg,
	}, nil
}

func (lw *fnLowerer) defaultRet() ir.Term {
	r := retOf(lw.retTy, lw.layouts)
	switch r.Kind {
	case ir.RetVoid, ir.RetAgg:
		return &ir.RetTerm{Val: nil}
	default: // RetScalar
		if r.Ty.IsFloat() {
			return &ir.RetTerm{Val: valPtr(ir.ImmF64Val(0))}
		}
		return &ir.RetTerm{Val: valPtr(ir.ImmIntVal(0))}
	}
}

// ---- id / block / slot management ----

func (lw *fnLowerer) freshVreg() ir.Vreg {
	v := lw.nextVreg
	lw.nextVreg++
	return v
}

func (lw *fnLowerer) allocVar(ty ir.Ty) varID {
	id := lw.nextVar
	lw.nextVar++
	lw.varTy = append(lw.varTy, ty)
	return id
}

func (lw *fnLowerer) addSlot(size, align uint32, kind ir.SlotKind, name string) ir.SlotId {
	id := ir.SlotId(len(lw.slots))
	lw.slots = append(lw.slots, ir.SlotInfo{Size: maxU32(size, 1), Align: maxU32(align, 1), Kind: kind, Name: name})
	return id
}

func (lw *fnLowerer) bindVar(name string, ty ast.Type, p place) {
	lw.scopes[len(lw.scopes)-1][name] = varInfo{ty: ty, place: p}
}

func (lw *fnLowerer) bindSSA(name string, ty ast.Type) varID {
	irty, ok := scalarIRTy(ty)
	if !ok {
		irty = ir.TyI64
	}
	id := lw.allocVar(irty)
	lw.bindVar(name, ty, place{kind: placeSsa, ssa: id})
	return id
}

func (lw *fnLowerer) lookup(name string) (varInfo, bool) {
	for i := len(lw.scopes) - 1; i >= 0; i-- {
		if info, ok := lw.scopes[i][name]; ok {
			return info, true
		}
	}
	return varInfo{}, false
}

func (lw *fnLowerer) newBlock() ir.BlockId {
	id := ir.BlockId(len(lw.blocks))
	lw.blocks = append(lw.blocks, ir.Block{ID: id, Term: &ir.Unreachable{}})
	lw.sealed = append(lw.sealed, false)
	lw.preds = append(lw.preds, nil)
	lw.incomplete = append(lw.incomplete, nil)
	return id
}

func (lw *fnLowerer) emit(inst ir.Inst) {
	lw.blocks[lw.cur].Insts = append(lw.blocks[lw.cur].Insts, inst)
}

func (lw *fnLowerer) terminate(term ir.Term) {
	cur := lw.cur
	for _, s := range ir.TermSuccessors(term) {
		lw.preds[s] = append(lw.preds[s], cur)
	}
	lw.blocks[cur].Term = term
	lw.curTerminated = true
}

func (lw *fnLowerer) switchTo(b ir.BlockId) {
	lw.cur = b
	lw.curTerminated = false
}

func (lw *fnLowerer) ensureLive() {
	if lw.curTerminated {
		b := lw.newBlock()
		lw.sealBlock(b)
		lw.switchTo(b)
	}
}

func (lw *fnLowerer) slotAddr(slot ir.SlotId, off uint32) ir.Val {
	dst := lw.freshVreg()
	lw.emit(&ir.SlotAddr{Dst: dst, Slot: slot, Off: off})
	return ir.RegVal(dst)
}

func (lw *fnLowerer) globalAddr(global ir.GlobalId, off uint32) ir.Val {
	dst := lw.freshVreg()
	lw.emit(&ir.GlobalAddr{Dst: dst, Global: global, Off: off})
	return ir.RegVal(dst)
}

// offsetAddr is base + off bytes, folding a zero offset away.
func (lw *fnLowerer) offsetAddr(base ir.Val, off uint32) ir.Val {
	if off == 0 {
		return base
	}
	dst := lw.freshVreg()
	lw.emit(&ir.PtrAdd{Dst: dst, Base: base, Index: ir.ImmIntVal(int64(off)), Stride: 1})
	return ir.RegVal(dst)
}

// ---- small helpers ----

func (lw *fnLowerer) exprTy(e *ast.Expr) ir.Ty {
	if e.Ty != nil {
		if t, ok := scalarIRTy(e.Ty); ok {
			return t
		}
	}
	return ir.TyI64
}

func (lw *fnLowerer) fieldTy(class, field string) (ast.Type, bool) {
	l, ok := lw.layouts.Get(class)
	if !ok {
		return nil, false
	}
	for _, f := range l.Fields {
		if f.Name == field {
			return f.Ty, true
		}
	}
	return nil, false
}

type fieldOffTy struct {
	off uint32
	ty  ast.Type
}

// aggregateFields is (offset, type) of each field of a class, in order.
func (lw *fnLowerer) aggregateFields(class string) []fieldOffTy {
	l, ok := lw.layouts.Get(class)
	if !ok {
		return nil
	}
	out := make([]fieldOffTy, len(l.Fields))
	for i, f := range l.Fields {
		out[i] = fieldOffTy{off: uint32(f.Offset), ty: f.Ty}
	}
	return out
}

// ---- Braun SSA construction ----

func (lw *fnLowerer) writeVariable(v varID, block ir.BlockId, val ir.Val) {
	lw.currentDef[varBlock{v, block}] = val
}

func (lw *fnLowerer) readVariable(v varID, block ir.BlockId) ir.Val {
	if val, ok := lw.currentDef[varBlock{v, block}]; ok {
		return val
	}
	return lw.readVariableRecursive(v, block)
}

func (lw *fnLowerer) readVariableRecursive(v varID, block ir.BlockId) ir.Val {
	ty := lw.varTy[v]
	var val ir.Val
	if !lw.sealed[block] {
		phi := lw.freshVreg()
		lw.blocks[block].Phis = append(lw.blocks[block].Phis, ir.Phi{Dst: phi, Ty: ty})
		lw.incomplete[block] = append(lw.incomplete[block], incompletePhi{v: v, phi: phi})
		val = ir.RegVal(phi)
	} else if len(lw.preds[block]) == 1 {
		p := lw.preds[block][0]
		val = lw.readVariable(v, p)
	} else {
		phi := lw.freshVreg()
		lw.blocks[block].Phis = append(lw.blocks[block].Phis, ir.Phi{Dst: phi, Ty: ty})
		lw.writeVariable(v, block, ir.RegVal(phi))
		lw.addPhiOperands(v, block, phi)
		val = ir.RegVal(phi)
	}
	lw.writeVariable(v, block, val)
	return val
}

func (lw *fnLowerer) addPhiOperands(v varID, block ir.BlockId, phi ir.Vreg) {
	preds := append([]ir.BlockId(nil), lw.preds[block]...)
	args := make([]ir.PhiArg, 0, len(preds))
	for _, p := range preds {
		val := lw.readVariable(v, p)
		args = append(args, ir.PhiArg{Pred: p, Val: val})
	}
	for i := range lw.blocks[block].Phis {
		if lw.blocks[block].Phis[i].Dst == phi {
			lw.blocks[block].Phis[i].Args = args
			break
		}
	}
}

func (lw *fnLowerer) sealBlock(block ir.BlockId) {
	pending := lw.incomplete[block]
	lw.incomplete[block] = nil
	for _, ip := range pending {
		lw.addPhiOperands(ip.v, block, ip.phi)
	}
	lw.sealed[block] = true
}

// ---- initializer lowering ----

func (lw *fnLowerer) initMemory(base ir.Val, ty ast.Type, init *ast.Expr) error {
	size := uint32(lw.layouts.SizeOf(ty))
	lw.emit(&ir.MemZero{Dst: base, Len: size})
	if init == nil {
		return nil
	}
	if ast.IsAggregate(ty) {
		switch init.Kind.(type) {
		case *ast.InitList, *ast.DesignatedInit:
			return lw.lowerInitInto(base, ty, init)
		default:
			src, err := lw.lowerAggregateAddr(init)
			if err != nil {
				return err
			}
			lw.emit(&ir.MemCpy{Dst: base, Src: src, Len: size})
		}
	} else {
		irty, _ := scalarIRTy(ty)
		v, vt, err := lw.lowerExpr(init)
		if err != nil {
			return err
		}
		v, err = lw.coerceToAST(v, vt, ty)
		if err != nil {
			return err
		}
		lw.emit(&ir.Store{Ty: irty, Addr: base, Val: v})
	}
	return nil
}

func (lw *fnLowerer) lowerInitInto(addr ir.Val, ty ast.Type, init *ast.Expr) error {
	switch k := init.Kind.(type) {
	case *ast.InitList:
		switch t := ty.(type) {
		case *ast.ArrayType:
			stride := uint32(lw.layouts.StrideOf(t.Elem))
			for i, item := range k.Elems {
				at := lw.offsetAddr(addr, uint32(i)*stride)
				if err := lw.lowerInitInto(at, t.Elem, item); err != nil {
					return err
				}
			}
			return nil
		case *ast.NamedType:
			fields := lw.aggregateFields(t.Name)
			for i, item := range k.Elems {
				if i >= len(fields) {
					break
				}
				at := lw.offsetAddr(addr, fields[i].off)
				if err := lw.lowerInitInto(at, fields[i].ty, item); err != nil {
					return err
				}
			}
			return nil
		default:
			return lowerErrAt(init.Span.Pos, "brace initializer on a scalar")
		}
	case *ast.DesignatedInit:
		class, ok := ty.(*ast.NamedType)
		if !ok {
			return lowerErrAt(init.Span.Pos, "designated initializer on a non-class")
		}
		for _, fld := range k.Fields {
			off, ok := lw.layouts.OffsetOf(class.Name, fld.Name)
			if !ok {
				return lowerErrAt(init.Span.Pos, "unknown field")
			}
			fty, ok := lw.fieldTy(class.Name, fld.Name)
			if !ok {
				return lowerErrAt(init.Span.Pos, "unknown field")
			}
			at := lw.offsetAddr(addr, uint32(off))
			if err := lw.lowerInitInto(at, fty, fld.Value); err != nil {
				return err
			}
		}
		return nil
	default:
		if ast.IsAggregate(ty) {
			size := uint32(lw.layouts.SizeOf(ty))
			src, err := lw.lowerAggregateAddr(init)
			if err != nil {
				return err
			}
			lw.emit(&ir.MemCpy{Dst: addr, Src: src, Len: size})
		} else {
			irty, _ := scalarIRTy(ty)
			v, vt, err := lw.lowerExpr(init)
			if err != nil {
				return err
			}
			v, err = lw.coerceToAST(v, vt, ty)
			if err != nil {
				return err
			}
			lw.emit(&ir.Store{Ty: irty, Addr: addr, Val: v})
		}
		return nil
	}
}

// ---- statements ----

func (lw *fnLowerer) lowerStmt(s *ast.Stmt) error {
	lw.ensureLive()
	switch k := s.Kind.(type) {
	case *ast.EmptyStmt, *ast.IncludeStmt:
		return nil
	case *ast.ExprStmt:
		return lw.lowerStmtExpr(k.Expr)
	case *ast.BlockStmt:
		lw.scopes = append(lw.scopes, map[string]varInfo{})
		for _, st := range k.Stmts {
			if err := lw.lowerStmt(st); err != nil {
				return err
			}
		}
		lw.scopes = lw.scopes[:len(lw.scopes)-1]
		return nil
	case *ast.LockStmt:
		// On the synchronous interpreter a lock block is already atomic, so it lowers
		// like an ordinary scoped block; a native backend would LOCK-prefix its RMW ops.
		lw.scopes = append(lw.scopes, map[string]varInfo{})
		for _, st := range k.Body {
			if err := lw.lowerStmt(st); err != nil {
				return err
			}
		}
		lw.scopes = lw.scopes[:len(lw.scopes)-1]
		return nil
	case *ast.VarDecl:
		for i := range k.Decls {
			d := &k.Decls[i]
			if err := lw.lowerDecl(d.Name, d.Ty, d.Init); err != nil {
				return err
			}
		}
		return nil
	case *ast.IfStmt:
		return lw.lowerIf(k.Cond, k.Then, k.Else)
	case *ast.WhileStmt:
		return lw.lowerWhile(k.Cond, k.Body)
	case *ast.DoWhileStmt:
		return lw.lowerDoWhile(k.Body, k.Cond)
	case *ast.ForStmt:
		return lw.lowerFor(k.Init, k.Cond, k.Step, k.Body)
	case *ast.SwitchStmt:
		return lw.lowerSwitch(k.Cond, k.Body, s.Span.Pos)
	case *ast.ReturnStmt:
		return lw.lowerReturn(k.Value)
	case *ast.BreakStmt:
		if len(lw.breakTargets) == 0 {
			return lowerErrAt(s.Span.Pos, "break outside a loop")
		}
		t := lw.breakTargets[len(lw.breakTargets)-1]
		lw.exitTryRegions(t.depth)
		lw.terminate(&ir.Br{Target: t.block})
		return nil
	case *ast.LabelStmt:
		b := lw.labelBlock(k.Name)
		lw.labelTryDepth[k.Name] = lw.tryDepth
		lw.terminate(&ir.Br{Target: b})
		lw.switchTo(b)
		return nil
	case *ast.GotoStmt:
		b := lw.labelBlock(k.Label)
		if depth, ok := lw.labelTryDepth[k.Label]; ok {
			lw.exitTryRegions(depth)
		}
		lw.terminate(&ir.Br{Target: b})
		return nil
	case *ast.TryStmt:
		return lw.lowerTry(k.Body, k.Handler)
	case *ast.ThrowStmt:
		return lw.lowerThrow(k.Value)
	default:
		return lowerErrAt(s.Span.Pos, "statement not yet lowered: "+stmtName(s.Kind))
	}
}

func (lw *fnLowerer) lowerReturn(e *ast.Expr) error {
	var term ir.Term
	if e != nil {
		switch r := retOf(lw.retTy, lw.layouts); r.Kind {
		case ir.RetVoid:
			if err := lw.lowerExprDiscard(e); err != nil {
				return err
			}
			term = &ir.RetTerm{Val: nil}
		case ir.RetAgg:
			src, err := lw.lowerAggregateAddr(e)
			if err != nil {
				return err
			}
			info, ok := lw.lookup("$sret")
			if !ok || info.place.kind != placeSsa {
				return NewLowerError("aggregate-returning function has no $sret", source.Pos{})
			}
			cur := lw.cur
			dst := lw.readVariable(info.place.ssa, cur)
			lw.emit(&ir.MemCpy{Dst: dst, Src: src, Len: r.Size})
			term = &ir.RetTerm{Val: nil}
		default: // RetScalar
			v, vt, err := lw.lowerExpr(e)
			if err != nil {
				return err
			}
			v = lw.coerce(v, vt, r.Ty)
			term = &ir.RetTerm{Val: valPtr(v)}
		}
	} else {
		term = &ir.RetTerm{Val: nil}
	}
	if lw.isEntry {
		lw.emitAtexitRun()
	}
	lw.terminate(term)
	return nil
}

// exitTryRegions emits a TryEnd for each try region a non-local exit escapes.
func (lw *fnLowerer) exitTryRegions(targetDepth int) {
	for i := targetDepth; i < lw.tryDepth; i++ {
		lw.emit(&ir.TryEnd{})
	}
}

func (lw *fnLowerer) lowerTry(body, handler ast.Stmts) error {
	pad := lw.newBlock()
	after := lw.newBlock()
	frame := lw.addSlot(excFrameSize, 8, ir.SlotKindExcFrame, "")
	lw.emit(&ir.TryBegin{Pad: pad, Frame: frame})

	lw.tryDepth++
	lw.scopes = append(lw.scopes, map[string]varInfo{})
	for _, s := range body {
		if err := lw.lowerStmt(s); err != nil {
			return err
		}
	}
	lw.scopes = lw.scopes[:len(lw.scopes)-1]
	lw.tryDepth--
	if !lw.curTerminated {
		lw.emit(&ir.TryEnd{})
		lw.terminate(&ir.Br{Target: after})
	}

	lw.sealBlock(pad)
	lw.switchTo(pad)
	lw.scopes = append(lw.scopes, map[string]varInfo{})
	for _, s := range handler {
		if err := lw.lowerStmt(s); err != nil {
			return err
		}
	}
	lw.scopes = lw.scopes[:len(lw.scopes)-1]
	if !lw.curTerminated {
		if err := lw.storeFsField("catch_except", ir.ImmIntVal(0)); err != nil {
			return err
		}
		lw.terminate(&ir.Br{Target: after})
	}

	lw.sealBlock(after)
	lw.switchTo(after)
	return nil
}

func (lw *fnLowerer) lowerThrow(val *ast.Expr) error {
	if val != nil {
		v, vt, err := lw.lowerExpr(val)
		if err != nil {
			return err
		}
		v = lw.coerce(v, vt, ir.TyI64)
		if err := lw.storeFsField("except_ch", v); err != nil {
			return err
		}
		if err := lw.storeFsField("catch_except", ir.ImmIntVal(1)); err != nil {
			return err
		}
		lw.terminate(&ir.Throw{Val: v})
	} else {
		if err := lw.storeFsField("catch_except", ir.ImmIntVal(1)); err != nil {
			return err
		}
		lw.terminate(&ir.Rethrow{})
	}
	return nil
}

// fsFieldAddr is the address of Fs->field.
func (lw *fnLowerer) fsFieldAddr(field string) (ir.Val, error) {
	g, ok := lw.globals["Fs"]
	if !ok {
		return ir.Val{}, NewLowerError("Fs is not available", source.Pos{})
	}
	fsGlobal := lw.globalAddr(g.gid, 0)
	dst := lw.freshVreg()
	lw.emit(&ir.Load{Dst: dst, Ty: ir.TyPtr, Addr: fsGlobal})
	off, ok := lw.layouts.OffsetOf("KTask", field)
	if !ok {
		return ir.Val{}, NewLowerError("KTask has no field "+field, source.Pos{})
	}
	return lw.offsetAddr(ir.RegVal(dst), uint32(off)), nil
}

func (lw *fnLowerer) storeFsField(field string, val ir.Val) error {
	addr, err := lw.fsFieldAddr(field)
	if err != nil {
		return err
	}
	lw.emit(&ir.Store{Ty: ir.TyI64, Addr: addr, Val: val})
	return nil
}

// emitAtexitRun runs the registered AtExit handlers, emitted only when a runtime
// defines __AtExitRun; a no-op otherwise.
func (lw *fnLowerer) emitAtexitRun() {
	if _, ok := lw.defined["__AtExitRun"]; ok {
		lw.emit(&ir.Call{
			Dst:    nil,
			Ret:    ir.VoidRet(),
			Callee: ir.DirectCallee("__AtExitRun"),
			Args:   nil,
			Sret:   nil,
		})
	}
}

func (lw *fnLowerer) lowerDecl(name string, ty ast.Type, init *ast.Expr) error {
	// A variable-length array (non-constant dimension) is not yet lowered.
	if at, ok := ty.(*ast.ArrayType); ok && at.Size != nil {
		if _, err := ast.ConstEvalIn(at.Size, lw.layouts); err != nil {
			return NewLowerError("variable-length array not yet lowered", source.Pos{})
		}
	}

	// A top-level VarDecl in @entry's outermost scope defines a global.
	if lw.isEntry && len(lw.scopes) == 1 {
		if g, ok := lw.globals[name]; ok {
			if _, promo := lw.promotable[name]; !promo {
				if init != nil {
					base := lw.globalAddr(g.gid, 0)
					if err := lw.initMemory(base, ty, init); err != nil {
						return err
					}
				}
				return nil
			}
		}
	}

	// The initializer is lowered before the new name is bound (so `I64 v = v+1;`
	// resolves to an outer v).
	_, taken := lw.addrTaken[name]
	useMem := lw.forceMem || ast.IsAggregate(ty) || taken
	if useMem {
		size := uint32(lw.layouts.SizeOf(ty))
		align := uint32(lw.layouts.AlignOf(ty))
		slot := lw.addSlot(size, align, ir.SlotKindLocal, name)
		base := lw.slotAddr(slot, 0)
		if err := lw.initMemory(base, ty, init); err != nil {
			return err
		}
		lw.bindVar(name, ty, place{kind: placeMem, mem: slot})
	} else {
		irty, ok := scalarIRTy(ty)
		if !ok {
			irty = ir.TyI64
		}
		var val ir.Val
		if init != nil {
			v, vt, err := lw.lowerExpr(init)
			if err != nil {
				return err
			}
			v, err = lw.coerceToAST(v, vt, ty)
			if err != nil {
				return err
			}
			val = v
		} else if irty.IsFloat() {
			val = ir.ImmF64Val(0)
		} else {
			val = ir.ImmIntVal(0)
		}
		id := lw.bindSSA(name, ty)
		lw.writeVariable(id, lw.cur, val)
	}
	return nil
}

func (lw *fnLowerer) labelBlock(name string) ir.BlockId {
	if b, ok := lw.labels[name]; ok {
		return b
	}
	b := lw.newBlock()
	lw.labels[name] = b
	return b
}

func (lw *fnLowerer) lowerIf(cond *ast.Expr, then *ast.Stmt, els *ast.Stmt) error {
	c, err := lw.lowerCond(cond)
	if err != nil {
		return err
	}
	thenB := lw.newBlock()
	elseB := lw.newBlock()
	join := lw.newBlock()
	falseTarget := join
	if els != nil {
		falseTarget = elseB
	}
	lw.terminate(&ir.CondBr{Cond: c, T: thenB, F: falseTarget})

	lw.sealBlock(thenB)
	lw.switchTo(thenB)
	if err := lw.lowerStmt(then); err != nil {
		return err
	}
	if !lw.curTerminated {
		lw.terminate(&ir.Br{Target: join})
	}

	if els != nil {
		lw.sealBlock(elseB)
		lw.switchTo(elseB)
		if err := lw.lowerStmt(els); err != nil {
			return err
		}
		if !lw.curTerminated {
			lw.terminate(&ir.Br{Target: join})
		}
	} else {
		lw.sealBlock(elseB)
	}

	lw.sealBlock(join)
	lw.switchTo(join)
	return nil
}

func (lw *fnLowerer) lowerWhile(cond *ast.Expr, body *ast.Stmt) error {
	header := lw.newBlock()
	lw.terminate(&ir.Br{Target: header})
	lw.switchTo(header)

	c, err := lw.lowerCond(cond)
	if err != nil {
		return err
	}
	bodyB := lw.newBlock()
	after := lw.newBlock()
	lw.terminate(&ir.CondBr{Cond: c, T: bodyB, F: after})

	lw.sealBlock(bodyB)
	lw.breakTargets = append(lw.breakTargets, breakTarget{after, lw.tryDepth})
	lw.switchTo(bodyB)
	if err := lw.lowerStmt(body); err != nil {
		return err
	}
	if !lw.curTerminated {
		lw.terminate(&ir.Br{Target: header})
	}
	lw.breakTargets = lw.breakTargets[:len(lw.breakTargets)-1]

	lw.sealBlock(header)
	lw.sealBlock(after)
	lw.switchTo(after)
	return nil
}

func (lw *fnLowerer) lowerDoWhile(body *ast.Stmt, cond *ast.Expr) error {
	bodyB := lw.newBlock()
	lw.terminate(&ir.Br{Target: bodyB})
	cont := lw.newBlock()
	after := lw.newBlock()

	lw.switchTo(bodyB)
	lw.breakTargets = append(lw.breakTargets, breakTarget{after, lw.tryDepth})
	if err := lw.lowerStmt(body); err != nil {
		return err
	}
	if !lw.curTerminated {
		lw.terminate(&ir.Br{Target: cont})
	}
	lw.breakTargets = lw.breakTargets[:len(lw.breakTargets)-1]

	lw.sealBlock(cont)
	lw.switchTo(cont)
	c, err := lw.lowerCond(cond)
	if err != nil {
		return err
	}
	lw.terminate(&ir.CondBr{Cond: c, T: bodyB, F: after})

	lw.sealBlock(bodyB)
	lw.sealBlock(after)
	lw.switchTo(after)
	return nil
}

func (lw *fnLowerer) lowerFor(init *ast.Stmt, cond *ast.Expr, step *ast.Expr, body *ast.Stmt) error {
	lw.scopes = append(lw.scopes, map[string]varInfo{})
	if init != nil {
		if err := lw.lowerStmt(init); err != nil {
			return err
		}
	}
	header := lw.newBlock()
	lw.terminate(&ir.Br{Target: header})
	lw.switchTo(header)

	bodyB := lw.newBlock()
	stepB := lw.newBlock()
	after := lw.newBlock()
	if cond != nil {
		c, err := lw.lowerCond(cond)
		if err != nil {
			return err
		}
		lw.terminate(&ir.CondBr{Cond: c, T: bodyB, F: after})
	} else {
		lw.terminate(&ir.Br{Target: bodyB})
	}

	lw.sealBlock(bodyB)
	lw.breakTargets = append(lw.breakTargets, breakTarget{after, lw.tryDepth})
	lw.switchTo(bodyB)
	if err := lw.lowerStmt(body); err != nil {
		return err
	}
	if !lw.curTerminated {
		lw.terminate(&ir.Br{Target: stepB})
	}
	lw.breakTargets = lw.breakTargets[:len(lw.breakTargets)-1]

	lw.sealBlock(stepB)
	lw.switchTo(stepB)
	if step != nil {
		if err := lw.lowerExprDiscard(step); err != nil {
			return err
		}
	}
	if !lw.curTerminated {
		lw.terminate(&ir.Br{Target: header})
	}

	lw.sealBlock(header)
	lw.sealBlock(after)
	lw.switchTo(after)
	lw.scopes = lw.scopes[:len(lw.scopes)-1]
	return nil
}

func isCaseLabel(s *ast.Stmt) bool {
	switch s.Kind.(type) {
	case *ast.CaseStmt, *ast.DefaultStmt:
		return true
	}
	return false
}

func (lw *fnLowerer) lowerSwitch(cond *ast.Expr, body *ast.Stmt, pos source.Pos) error {
	blk, ok := body.Kind.(*ast.BlockStmt)
	if !ok {
		return lowerErrAt(pos, "switch body must be a block")
	}
	stmts := blk.Stmts

	sv, st, err := lw.lowerExpr(cond)
	if err != nil {
		return err
	}
	sval := lw.coerce(sv, st, ir.TyI64)

	startIdx := -1
	firstCase := -1
	endIdx := -1
	for i, s := range stmts {
		if _, ok := s.Kind.(*ast.SwitchStart); ok && startIdx == -1 {
			startIdx = i
		}
		if firstCase == -1 && isCaseLabel(s) {
			firstCase = i
		}
		if _, ok := s.Kind.(*ast.SwitchEnd); ok && endIdx == -1 {
			endIdx = i
		}
	}
	// Prologue range [startIdx+1, prologueEnd).
	prologueActive := startIdx != -1
	prologueEnd := len(stmts)
	if firstCase != -1 {
		prologueEnd = firstCase
	}
	inPrologue := func(i int) bool {
		return prologueActive && i > startIdx && i < prologueEnd
	}

	lw.scopes = append(lw.scopes, map[string]varInfo{})
	exit := lw.newBlock()

	if prologueActive {
		for i := startIdx + 1; i < prologueEnd; i++ {
			if err := lw.lowerStmt(stmts[i]); err != nil {
				return err
			}
		}
	}

	blockAt := map[int]ir.BlockId{}
	hasDefault := false
	var defaultBlock ir.BlockId
	for i, s := range stmts {
		switch s.Kind.(type) {
		case *ast.CaseStmt:
			blockAt[i] = lw.newBlock()
		case *ast.DefaultStmt:
			b := lw.newBlock()
			blockAt[i] = b
			defaultBlock = b
			hasDefault = true
		}
	}
	hasEnd := endIdx != -1
	var endBlock ir.BlockId
	if hasEnd {
		endBlock = lw.newBlock()
	}
	gap := exit
	if hasDefault {
		gap = defaultBlock
	} else if hasEnd {
		gap = endBlock
	}

	// Resolve case-label values, including HolyC's numberless `case:` (its value is
	// the next integer after the previous case; the first such case is 0). A switch
	// whose labels are all constant lowers to a jump table; otherwise to a compare
	// chain. A numberless case is only meaningful with constant labels.
	type caseVal struct{ lo, hi int64 }
	caseVals := map[int]caseVal{}
	allConst := true
	hasAuto := false
	autoNext := int64(0)
	for i, s := range stmts {
		c, ok := s.Kind.(*ast.CaseStmt)
		if !ok {
			continue
		}
		if c.Lo == nil { // numberless `case:`
			hasAuto = true
			caseVals[i] = caseVal{autoNext, autoNext}
			autoNext++
			continue
		}
		lo, errLo := ast.ConstEval(c.Lo)
		if errLo != nil {
			allConst = false
			continue
		}
		hi := lo
		if c.Hi != nil {
			h, errHi := ast.ConstEval(c.Hi)
			if errHi != nil {
				allConst = false
				continue
			}
			hi = h
		}
		caseVals[i] = caseVal{lo, hi}
		autoNext = hi + 1
	}
	if hasAuto && !allConst {
		return lowerErrAt(pos, "a numberless `case:` requires every case label in the switch to be a constant")
	}

	if allConst {
		var cases []ir.SwitchCase
		for i, s := range stmts {
			if _, ok := s.Kind.(*ast.CaseStmt); ok {
				cv := caseVals[i]
				cases = append(cases, ir.SwitchCase{Lo: cv.lo, Hi: cv.hi, Block: blockAt[i]})
			}
		}
		lw.terminate(&ir.Switch{Val: sval, Ty: ir.TyI64, Signed: true, Cases: cases, Default: gap})
	} else {
		for i, s := range stmts {
			c, ok := s.Kind.(*ast.CaseStmt)
			if !ok {
				continue
			}
			tgt := blockAt[i]
			lv, lt, err := lw.lowerExpr(c.Lo)
			if err != nil {
				return err
			}
			loV := lw.coerce(lv, lt, ir.TyI64)
			if c.Hi == nil {
				next := lw.newBlock()
				lw.terminate(&ir.CondBr{Cond: ir.CmpCond(ir.CmpEq, ir.TyI64, true, sval, loV), T: tgt, F: next})
				lw.sealBlock(next)
				lw.switchTo(next)
			} else {
				loOK := lw.newBlock()
				next := lw.newBlock()
				lw.terminate(&ir.CondBr{Cond: ir.CmpCond(ir.CmpGe, ir.TyI64, true, sval, loV), T: loOK, F: next})
				lw.sealBlock(loOK)
				lw.switchTo(loOK)
				hv, ht, err := lw.lowerExpr(c.Hi)
				if err != nil {
					return err
				}
				hiV := lw.coerce(hv, ht, ir.TyI64)
				lw.terminate(&ir.CondBr{Cond: ir.CmpCond(ir.CmpLe, ir.TyI64, true, sval, hiV), T: tgt, F: next})
				lw.sealBlock(next)
				lw.switchTo(next)
			}
		}
		lw.terminate(&ir.Br{Target: gap})
	}

	// Emit the body, one block per case/default, with explicit fall-through.
	lw.breakTargets = append(lw.breakTargets, breakTarget{exit, lw.tryDepth})
	for i, s := range stmts {
		if inPrologue(i) {
			continue
		}
		switch s.Kind.(type) {
		case *ast.SwitchStart:
			// nothing
		case *ast.CaseStmt, *ast.DefaultStmt:
			b := blockAt[i]
			if !lw.curTerminated {
				lw.terminate(&ir.Br{Target: b})
			}
			lw.switchTo(b)
			lw.sealBlock(b)
		case *ast.SwitchEnd:
			b := endBlock
			if !lw.curTerminated {
				lw.terminate(&ir.Br{Target: b})
			}
			lw.switchTo(b)
			lw.sealBlock(b)
		default:
			if err := lw.lowerStmt(s); err != nil {
				return err
			}
		}
	}
	if !lw.curTerminated {
		lw.terminate(&ir.Br{Target: exit})
	}
	lw.breakTargets = lw.breakTargets[:len(lw.breakTargets)-1]

	lw.sealBlock(exit)
	lw.switchTo(exit)
	lw.scopes = lw.scopes[:len(lw.scopes)-1]
	return nil
}

func (lw *fnLowerer) lowerStmtExpr(e *ast.Expr) error {
	switch k := e.Kind.(type) {
	case *ast.StrLit:
		// A bare string statement is sugar for Print("..."), so HolyC interprets %
		// there. Fast-path a %-free literal to a direct StdWrite (identical output, no
		// stdio dependency); route anything containing % through Print so its format
		// specifiers — and %% — are handled.
		if strings.IndexByte(k.Value, '%') >= 0 {
			_, _, err := lw.lowerNamedCall("Print", ast.Exprs{e}, e.Span.Pos)
			return err
		}
		lw.emitStringPrint(k.Value)
		return nil
	case *ast.CommaExpr:
		_, _, err := lw.lowerNamedCall("Print", k.Exprs, e.Span.Pos)
		return err
	default:
		return lw.lowerExprDiscard(e)
	}
}

func (lw *fnLowerer) lowerExprDiscard(e *ast.Expr) error {
	_, _, err := lw.lowerExpr(e)
	return err
}

func (lw *fnLowerer) emitStringPrint(s string) {
	length := int64(len(s))
	id := lw.strings.intern(s)
	addr := lw.freshVreg()
	lw.emit(&ir.StrAddr{Dst: addr, Str: id})
	lw.emit(&ir.PrimInst{
		Dst:  nil,
		Prim: ir.Prim{Kind: ir.PrimStdWrite},
		Args: []ir.Val{ir.ImmIntVal(1), ir.RegVal(addr), ir.ImmIntVal(length)},
	})
}

func stmtName(s ast.StmtKind) string {
	switch s.(type) {
	case *ast.SwitchStmt:
		return "switch"
	case *ast.CaseStmt:
		return "case"
	case *ast.DefaultStmt:
		return "default"
	case *ast.SwitchStart:
		return "start:"
	case *ast.SwitchEnd:
		return "end:"
	case *ast.TryStmt:
		return "try"
	case *ast.ThrowStmt:
		return "throw"
	case *ast.FuncDef:
		return "nested function"
	case *ast.ClassDef:
		return "class"
	default:
		return "statement"
	}
}

// ---- expressions ----

func (lw *fnLowerer) lowerCond(e *ast.Expr) (ir.Cond, error) {
	if b, ok := e.Kind.(*ast.BinaryExpr); ok {
		if cmp, ok := cmpOp(b.Op); ok {
			if !isPtrLike(b.Lhs) && !isPtrLike(b.Rhs) {
				ty := promoted(b.Lhs, b.Rhs)
				signed := signedRel(b.Lhs, b.Rhs)
				l, lt, err := lw.lowerExpr(b.Lhs)
				if err != nil {
					return ir.Cond{}, err
				}
				r, rt, err := lw.lowerExpr(b.Rhs)
				if err != nil {
					return ir.Cond{}, err
				}
				l = lw.coerce(l, lt, ty)
				r = lw.coerce(r, rt, ty)
				return ir.CmpCond(cmp, ty, signed, l, r), nil
			}
		}
	}
	v, vt, err := lw.lowerExpr(e)
	if err != nil {
		return ir.Cond{}, err
	}
	return ir.NonZeroCond(v, vt), nil
}

func (lw *fnLowerer) lowerExpr(e *ast.Expr) (ir.Val, ir.Ty, error) {
	pos := e.Span.Pos
	switch k := e.Kind.(type) {
	case *ast.IntLit:
		return ir.ImmIntVal(k.Value), lw.exprTy(e), nil
	case *ast.CharLit:
		return ir.ImmIntVal(k.Value), lw.exprTy(e), nil
	case *ast.FloatLit:
		return ir.ImmF64Val(math.Float64bits(k.Value)), ir.TyF64, nil
	case *ast.StrLit:
		id := lw.strings.intern(k.Value)
		dst := lw.freshVreg()
		lw.emit(&ir.StrAddr{Dst: dst, Str: id})
		return ir.RegVal(dst), ir.TyPtr, nil
	case *ast.LastClassExpr:
		// A `lastclass` with no preceding-argument context (used outside a default
		// position) is the empty string; the default-fill path supplies the real
		// class name at the call site.
		id := lw.strings.intern("")
		dst := lw.freshVreg()
		lw.emit(&ir.StrAddr{Dst: dst, Str: id})
		return ir.RegVal(dst), ir.TyPtr, nil
	case *ast.Ident, *ast.IndexExpr, *ast.MemberExpr:
		return lw.lowerLvalueRvalue(e)
	case *ast.UnaryExpr:
		if k.Op == ast.UnOpDeref {
			// Dereferencing a function pointer is a no-op: *fp (and **fp, …) name the
			// same callable pointer — there is nothing in memory to load — so the
			// explicit-deref call form (*fp)(x) behaves like fp(x). Every other deref
			// is a genuine load through an lvalue.
			if _, ok := e.Ty.(*ast.FuncPtrType); ok {
				return lw.lowerExpr(k.Expr)
			}
			return lw.lowerLvalueRvalue(e)
		}
		return lw.lowerUnary(k.Op, k.Expr, e)
	case *ast.PostfixExpr:
		return lw.lowerPostfix(k.Op, k.Expr)
	case *ast.BinaryExpr:
		return lw.lowerBinary(k.Op, k.Lhs, k.Rhs, e)
	case *ast.AssignExpr:
		return lw.lowerAssign(k.Op, k.Target, k.Value)
	case *ast.CallExpr:
		return lw.lowerCall(k.Callee, k.Args, e)
	case *ast.CastExpr:
		v, vt, err := lw.lowerExpr(k.Expr)
		if err != nil {
			return ir.Val{}, 0, err
		}
		return lw.coerceToASTTyped(v, vt, k.Ty)
	case *ast.SizeofExpr:
		var sz uint64
		if k.Type != nil {
			sz = lw.layouts.SizeOf(k.Type)
		} else {
			if k.Expr.Ty == nil {
				return ir.Val{}, 0, lowerErrAt(pos, "sizeof of untyped expression")
			}
			sz = lw.layouts.SizeOf(k.Expr.Ty)
		}
		return ir.ImmIntVal(int64(sz)), ir.TyI64, nil
	case *ast.OffsetExpr:
		off, ok := lw.layouts.NestedOffsetOf(k.Class, k.Path)
		if !ok {
			return ir.Val{}, 0, lowerErrAt(pos, "offset of unknown member")
		}
		return ir.ImmIntVal(int64(off)), ir.TyI64, nil
	case *ast.CommaExpr:
		last := ir.ImmIntVal(0)
		lastTy := ir.TyI64
		for _, sub := range k.Exprs {
			v, vt, err := lw.lowerExpr(sub)
			if err != nil {
				return ir.Val{}, 0, err
			}
			last, lastTy = v, vt
		}
		return last, lastTy, nil
	default:
		return ir.Val{}, 0, lowerErrAt(pos, "expression not yet lowered")
	}
}

func (lw *fnLowerer) lowerLvalueRvalue(e *ast.Expr) (ir.Val, ir.Ty, error) {
	if id, ok := e.Kind.(*ast.Ident); ok {
		if info, found := lw.lookup(id.Name); found {
			if info.place.kind == placeSsa && !ast.IsAggregate(info.ty) {
				ty, ok := scalarIRTy(info.ty)
				if !ok {
					ty = ir.TyI64
				}
				return lw.readVariable(info.place.ssa, lw.cur), ty, nil
			}
		} else if _, isSig := lw.sigs[id.Name]; isSig {
			// A bare function name is a zero-argument call.
			return lw.lowerNamedCall(id.Name, nil, e.Span.Pos)
		}
	}
	lv, err := lw.lowerLvalue(e)
	if err != nil {
		return ir.Val{}, 0, err
	}
	switch lv.ast_.(type) {
	case *ast.ArrayType:
		addr, ok := lvalueAddr(lv)
		if !ok {
			return ir.Val{}, 0, lowerErrAt(e.Span.Pos, "array lvalue has no address")
		}
		return addr, ir.TyPtr, nil
	case *ast.NamedType:
		return ir.Val{}, 0, lowerErrAt(e.Span.Pos, "aggregate value in scalar context not yet lowered")
	default:
		return lw.loadLvalue(lv)
	}
}

func (lw *fnLowerer) lowerUnary(op ast.UnOp, expr *ast.Expr, whole *ast.Expr) (ir.Val, ir.Ty, error) {
	switch op {
	case ast.UnOpPos:
		return lw.lowerExpr(expr)
	case ast.UnOpNeg:
		v, vt, err := lw.lowerExpr(expr)
		if err != nil {
			return ir.Val{}, 0, err
		}
		ty := ir.TyI64
		if vt.IsFloat() {
			ty = ir.TyF64
		}
		v = lw.coerce(v, vt, ty)
		dst := lw.freshVreg()
		lw.emit(&ir.Un{Dst: dst, Op: ir.UnNeg, Ty: ty, Src: v})
		return ir.RegVal(dst), ty, nil
	case ast.UnOpBitNot:
		v, vt, err := lw.lowerExpr(expr)
		if err != nil {
			return ir.Val{}, 0, err
		}
		v = lw.coerce(v, vt, ir.TyI64)
		dst := lw.freshVreg()
		lw.emit(&ir.Un{Dst: dst, Op: ir.UnBitNot, Ty: ir.TyI64, Src: v})
		return ir.RegVal(dst), ir.TyI64, nil
	case ast.UnOpNot:
		v, vt, err := lw.lowerExpr(expr)
		if err != nil {
			return ir.Val{}, 0, err
		}
		dst := lw.freshVreg()
		zero := ir.ImmIntVal(0)
		if vt.IsFloat() {
			zero = ir.ImmF64Val(0)
		}
		lw.emit(&ir.Cmp{Dst: dst, Op: ir.CmpEq, Ty: vt, Signed: false, Lhs: v, Rhs: zero})
		return ir.RegVal(dst), ir.TyI64, nil
	case ast.UnOpAddrOf:
		if id, ok := expr.Kind.(*ast.Ident); ok {
			if _, found := lw.lookup(id.Name); !found {
				if _, isSig := lw.sigs[id.Name]; isSig {
					dst := lw.freshVreg()
					lw.emit(&ir.FuncAddr{Dst: dst, Func: id.Name})
					return ir.RegVal(dst), ir.TyPtr, nil
				}
			}
		}
		lv, err := lw.lowerLvalue(expr)
		if err != nil {
			return ir.Val{}, 0, err
		}
		addr, ok := lvalueAddr(lv)
		if !ok {
			return ir.Val{}, 0, lowerErrAt(whole.Span.Pos, "cannot take address")
		}
		return addr, ir.TyPtr, nil
	case ast.UnOpPreInc, ast.UnOpPreDec:
		lv, err := lw.lowerLvalue(expr)
		if err != nil {
			return ir.Val{}, 0, err
		}
		old, ty, err := lw.loadLvalue(lv)
		if err != nil {
			return ir.Val{}, 0, err
		}
		nv := lw.incDec(old, ty, op == ast.UnOpPreInc, lv)
		lw.storeLvalue(lv, nv)
		return nv, ty, nil
	default: // UnOpDeref handled by lowerLvalueRvalue
		return ir.Val{}, 0, lowerErrAt(whole.Span.Pos, "unary operator not yet lowered")
	}
}

func (lw *fnLowerer) lowerPostfix(op ast.PostOp, expr *ast.Expr) (ir.Val, ir.Ty, error) {
	lv, err := lw.lowerLvalue(expr)
	if err != nil {
		return ir.Val{}, 0, err
	}
	old, ty, err := lw.loadLvalue(lv)
	if err != nil {
		return ir.Val{}, 0, err
	}
	nv := lw.incDec(old, ty, op == ast.PostOpInc, lv)
	lw.storeLvalue(lv, nv)
	return old, ty, nil
}

func (lw *fnLowerer) incDec(old ir.Val, ty ir.Ty, inc bool, lv lvalue) ir.Val {
	if ty == ir.TyPtr {
		stride := int64(1)
		if e := derefTy(lv.ast_); e != nil {
			stride = int64(lw.layouts.StrideOf(e))
		}
		step := stride
		if !inc {
			step = -stride
		}
		dst := lw.freshVreg()
		lw.emit(&ir.PtrAdd{Dst: dst, Base: old, Index: ir.ImmIntVal(step), Stride: 1})
		return ir.RegVal(dst)
	}
	pty := ir.TyI64
	one := ir.ImmIntVal(1)
	if ty.IsFloat() {
		pty = ir.TyF64
		one = ir.ImmF64Val(math.Float64bits(1.0))
	}
	op := ir.BinAdd
	if !inc {
		op = ir.BinSub
	}
	dst := lw.freshVreg()
	lw.emit(&ir.Bin{Dst: dst, Op: op, Ty: pty, Signed: true, Lhs: old, Rhs: one})
	return lw.coerce(ir.RegVal(dst), pty, ty)
}

func (lw *fnLowerer) lowerBinary(op ast.BinOp, lhs, rhs *ast.Expr, whole *ast.Expr) (ir.Val, ir.Ty, error) {
	if op == ast.BinOpAnd || op == ast.BinOpOr {
		return lw.lowerLogical(op, lhs, rhs)
	}
	if op == ast.BinOpLogXor {
		return lw.lowerLogXor(lhs, rhs)
	}
	if op == ast.BinOpPow {
		return lw.lowerPow(lhs, rhs)
	}
	lptr := isPtrLike(lhs)
	rptr := isPtrLike(rhs)
	if (lptr || rptr) && (op == ast.BinOpAdd || op == ast.BinOpSub) {
		return lw.lowerPtrArith(op, lhs, rhs, lptr, rptr)
	}
	if cmp, ok := cmpOp(op); ok {
		if lptr || rptr {
			l, err := lw.lowerPtrValue(lhs)
			if err != nil {
				return ir.Val{}, 0, err
			}
			r, err := lw.lowerPtrValue(rhs)
			if err != nil {
				return ir.Val{}, 0, err
			}
			dst := lw.freshVreg()
			lw.emit(&ir.Cmp{Dst: dst, Op: cmp, Ty: ir.TyPtr, Signed: false, Lhs: l, Rhs: r})
			return ir.RegVal(dst), ir.TyI64, nil
		}
		ty := promoted(lhs, rhs)
		signed := signedRel(lhs, rhs)
		l, lt, err := lw.lowerExpr(lhs)
		if err != nil {
			return ir.Val{}, 0, err
		}
		r, rt, err := lw.lowerExpr(rhs)
		if err != nil {
			return ir.Val{}, 0, err
		}
		l = lw.coerce(l, lt, ty)
		r = lw.coerce(r, rt, ty)
		dst := lw.freshVreg()
		lw.emit(&ir.Cmp{Dst: dst, Op: cmp, Ty: ty, Signed: signed, Lhs: l, Rhs: r})
		return ir.RegVal(dst), ir.TyI64, nil
	}
	ty := promoted(lhs, rhs)
	signed := signedLeft(lhs)
	irop, ok := arithOp(op)
	if !ok {
		return ir.Val{}, 0, lowerErrAt(whole.Span.Pos, "binary operator not yet lowered")
	}
	l, lt, err := lw.lowerExpr(lhs)
	if err != nil {
		return ir.Val{}, 0, err
	}
	l = lw.coerce(l, lt, ty)
	r, rt, err := lw.lowerExpr(rhs)
	if err != nil {
		return ir.Val{}, 0, err
	}
	r = lw.coerce(r, rt, ty)
	dst := lw.freshVreg()
	lw.emit(&ir.Bin{Dst: dst, Op: irop, Ty: ty, Signed: signed, Lhs: l, Rhs: r})
	return ir.RegVal(dst), ty, nil
}

func (lw *fnLowerer) lowerPtrArith(op ast.BinOp, lhs, rhs *ast.Expr, lptr, rptr bool) (ir.Val, ir.Ty, error) {
	if op == ast.BinOpSub && lptr && rptr {
		stride := int64(1)
		if e := derefTy(lhs.Ty); e != nil {
			stride = int64(lw.layouts.StrideOf(e))
		}
		a, err := lw.lowerPtrValue(lhs)
		if err != nil {
			return ir.Val{}, 0, err
		}
		b, err := lw.lowerPtrValue(rhs)
		if err != nil {
			return ir.Val{}, 0, err
		}
		diff := lw.freshVreg()
		lw.emit(&ir.Bin{Dst: diff, Op: ir.BinSub, Ty: ir.TyI64, Signed: true, Lhs: a, Rhs: b})
		res := lw.freshVreg()
		if stride < 1 {
			stride = 1
		}
		lw.emit(&ir.Bin{Dst: res, Op: ir.BinDiv, Ty: ir.TyI64, Signed: true, Lhs: ir.RegVal(diff), Rhs: ir.ImmIntVal(stride)})
		return ir.RegVal(res), ir.TyI64, nil
	}
	ptrE, intE := lhs, rhs
	if !lptr {
		ptrE, intE = rhs, lhs
	}
	stride := uint32(1)
	if e := derefTy(ptrE.Ty); e != nil {
		stride = uint32(lw.layouts.StrideOf(e))
	}
	p, err := lw.lowerPtrValue(ptrE)
	if err != nil {
		return ir.Val{}, 0, err
	}
	i, it, err := lw.lowerExpr(intE)
	if err != nil {
		return ir.Val{}, 0, err
	}
	i = lw.coerce(i, it, ir.TyI64)
	if op == ast.BinOpSub {
		neg := lw.freshVreg()
		lw.emit(&ir.Un{Dst: neg, Op: ir.UnNeg, Ty: ir.TyI64, Src: i})
		i = ir.RegVal(neg)
	}
	dst := lw.freshVreg()
	lw.emit(&ir.PtrAdd{Dst: dst, Base: p, Index: i, Stride: stride})
	return ir.RegVal(dst), ir.TyPtr, nil
}

func (lw *fnLowerer) lowerPtrValue(e *ast.Expr) (ir.Val, error) {
	v, vt, err := lw.lowerExpr(e)
	if err != nil {
		return ir.Val{}, err
	}
	return lw.coerce(v, vt, ir.TyPtr), nil
}

func (lw *fnLowerer) lowerLogical(op ast.BinOp, lhs, rhs *ast.Expr) (ir.Val, ir.Ty, error) {
	res := lw.allocVar(ir.TyI64)
	rhsB := lw.newBlock()
	shortB := lw.newBlock()
	join := lw.newBlock()

	c, err := lw.lowerCond(lhs)
	if err != nil {
		return ir.Val{}, 0, err
	}
	var t, f ir.BlockId
	if op == ast.BinOpAnd {
		t, f = rhsB, shortB
	} else {
		t, f = shortB, rhsB
	}
	lw.terminate(&ir.CondBr{Cond: c, T: t, F: f})

	lw.sealBlock(shortB)
	lw.switchTo(shortB)
	shortVal := ir.ImmIntVal(0)
	if op != ast.BinOpAnd {
		shortVal = ir.ImmIntVal(1)
	}
	lw.writeVariable(res, shortB, shortVal)
	lw.terminate(&ir.Br{Target: join})

	lw.sealBlock(rhsB)
	lw.switchTo(rhsB)
	rv, rt, err := lw.lowerExpr(rhs)
	if err != nil {
		return ir.Val{}, 0, err
	}
	norm := lw.freshVreg()
	zero := ir.ImmIntVal(0)
	if rt.IsFloat() {
		zero = ir.ImmF64Val(0)
	}
	lw.emit(&ir.Cmp{Dst: norm, Op: ir.CmpNe, Ty: rt, Signed: false, Lhs: rv, Rhs: zero})
	lw.writeVariable(res, lw.cur, ir.RegVal(norm))
	lw.terminate(&ir.Br{Target: join})

	lw.sealBlock(join)
	lw.switchTo(join)
	v := lw.readVariable(res, join)
	return v, ir.TyI64, nil
}

// lowerBoolNorm lowers e to an I64 0/1 truth value (e != 0), handling a float e by
// comparing against 0.0.
func (lw *fnLowerer) lowerBoolNorm(e *ast.Expr) (ir.Val, error) {
	v, t, err := lw.lowerExpr(e)
	if err != nil {
		return ir.Val{}, err
	}
	zero := ir.ImmIntVal(0)
	if t.IsFloat() {
		zero = ir.ImmF64Val(0)
	}
	dst := lw.freshVreg()
	lw.emit(&ir.Cmp{Dst: dst, Op: ir.CmpNe, Ty: t, Signed: false, Lhs: v, Rhs: zero})
	return ir.RegVal(dst), nil
}

// lowerLogXor lowers `a ^^ b` (HolyC logical XOR): both sides are evaluated (no
// short-circuit), normalised to 0/1, and XORed — the result is 1 iff exactly one
// operand is truthy.
func (lw *fnLowerer) lowerLogXor(lhs, rhs *ast.Expr) (ir.Val, ir.Ty, error) {
	l, err := lw.lowerBoolNorm(lhs)
	if err != nil {
		return ir.Val{}, 0, err
	}
	r, err := lw.lowerBoolNorm(rhs)
	if err != nil {
		return ir.Val{}, 0, err
	}
	dst := lw.freshVreg()
	lw.emit(&ir.Bin{Dst: dst, Op: ir.BinBitXor, Ty: ir.TyI64, Signed: false, Lhs: l, Rhs: r})
	return ir.RegVal(dst), ir.TyI64, nil
}

// lowerPow lowers `base ` exp` (HolyC backtick exponentiation): both operands are
// coerced to F64 and combined with the BinPow op (math.Pow), yielding an F64.
func (lw *fnLowerer) lowerPow(lhs, rhs *ast.Expr) (ir.Val, ir.Ty, error) {
	l, lt, err := lw.lowerExpr(lhs)
	if err != nil {
		return ir.Val{}, 0, err
	}
	l = lw.coerce(l, lt, ir.TyF64)
	r, rt, err := lw.lowerExpr(rhs)
	if err != nil {
		return ir.Val{}, 0, err
	}
	r = lw.coerce(r, rt, ir.TyF64)
	dst := lw.freshVreg()
	lw.emit(&ir.Bin{Dst: dst, Op: ir.BinPow, Ty: ir.TyF64, Signed: false, Lhs: l, Rhs: r})
	return ir.RegVal(dst), ir.TyF64, nil
}

func (lw *fnLowerer) lowerAssign(op ast.AssignOp, tgt, value *ast.Expr) (ir.Val, ir.Ty, error) {
	if tgt.Ty != nil && ast.IsAggregate(tgt.Ty) {
		if op != ast.AssignOpAssign {
			return ir.Val{}, 0, lowerErrAt(tgt.Span.Pos, "compound assignment on an aggregate")
		}
		tty := tgt.Ty
		dst, err := lw.lowerAggregateAddr(tgt)
		if err != nil {
			return ir.Val{}, 0, err
		}
		src, err := lw.lowerAggregateAddr(value)
		if err != nil {
			return ir.Val{}, 0, err
		}
		length := uint32(lw.layouts.SizeOf(tty))
		lw.emit(&ir.MemCpy{Dst: dst, Src: src, Len: length})
		return dst, ir.TyPtr, nil
	}

	lv, err := lw.lowerLvalue(tgt)
	if err != nil {
		return ir.Val{}, 0, err
	}
	astTy := lv.ast_
	if op == ast.AssignOpAssign {
		v, vt, err := lw.lowerExpr(value)
		if err != nil {
			return ir.Val{}, 0, err
		}
		v, err = lw.coerceToAST(v, vt, astTy)
		if err != nil {
			return ir.Val{}, 0, err
		}
		lw.storeLvalue(lv, v)
		irty, ok := scalarIRTy(astTy)
		if !ok {
			irty = ir.TyI64
		}
		return v, irty, nil
	}

	targetIRTy, ok := scalarIRTy(astTy)
	if !ok {
		targetIRTy = ir.TyI64
	}
	if targetIRTy == ir.TyPtr && (op == ast.AssignOpAdd || op == ast.AssignOpSub) {
		old, _, err := lw.loadLvalue(lv)
		if err != nil {
			return ir.Val{}, 0, err
		}
		stride := uint32(1)
		if e := derefTy(astTy); e != nil {
			stride = uint32(lw.layouts.StrideOf(e))
		}
		i, it, err := lw.lowerExpr(value)
		if err != nil {
			return ir.Val{}, 0, err
		}
		i = lw.coerce(i, it, ir.TyI64)
		if op == ast.AssignOpSub {
			neg := lw.freshVreg()
			lw.emit(&ir.Un{Dst: neg, Op: ir.UnNeg, Ty: ir.TyI64, Src: i})
			i = ir.RegVal(neg)
		}
		dst := lw.freshVreg()
		lw.emit(&ir.PtrAdd{Dst: dst, Base: old, Index: i, Stride: stride})
		lw.storeLvalue(lv, ir.RegVal(dst))
		return ir.RegVal(dst), ir.TyPtr, nil
	}

	pty := ir.TyI64
	if targetIRTy.IsFloat() || value.Ty == ast.PrimTypeF64 {
		pty = ir.TyF64
	}
	old, ot, err := lw.loadLvalue(lv)
	if err != nil {
		return ir.Val{}, 0, err
	}
	old = lw.coerce(old, ot, pty)
	rv, rt, err := lw.lowerExpr(value)
	if err != nil {
		return ir.Val{}, 0, err
	}
	rv = lw.coerce(rv, rt, pty)
	irop, _ := arithOp(compoundBinop(op))
	dst := lw.freshVreg()
	lw.emit(&ir.Bin{Dst: dst, Op: irop, Ty: pty, Signed: signedLeft(tgt), Lhs: old, Rhs: rv})
	res, err := lw.coerceToAST(ir.RegVal(dst), pty, astTy)
	if err != nil {
		return ir.Val{}, 0, err
	}
	lw.storeLvalue(lv, res)
	return res, targetIRTy, nil
}

func (lw *fnLowerer) lowerCall(callee *ast.Expr, args ast.Exprs, whole *ast.Expr) (ir.Val, ir.Ty, error) {
	pos := whole.Span.Pos
	if id, ok := callee.Kind.(*ast.Ident); ok {
		_, isLocal := lw.lookup(id.Name)
		_, isGlobal := lw.globals[id.Name]
		if !isLocal && !isGlobal {
			return lw.lowerNamedCall(id.Name, args, pos)
		}
	}
	return lw.lowerIndirectCall(callee, args, pos)
}

func (lw *fnLowerer) lowerIndirectCall(callee *ast.Expr, args ast.Exprs, pos source.Pos) (ir.Val, ir.Ty, error) {
	fp, ok := callee.Ty.(*ast.FuncPtrType)
	if !ok {
		return ir.Val{}, 0, lowerErrAt(pos, "indirect call on a non-function-pointer")
	}
	retTy := fp.Ret
	params := fp.Params
	ret := retOf(retTy, lw.layouts)
	calleeVal, err := lw.lowerPtrValue(callee)
	if err != nil {
		return ir.Val{}, 0, err
	}
	irArgs := make([]ir.ArgVal, 0, len(args))
	for i, a := range args {
		if i < len(params) {
			arg, err := lw.lowerFixedArg(a, params[i], pos)
			if err != nil {
				return ir.Val{}, 0, err
			}
			irArgs = append(irArgs, arg)
		} else {
			v, vt, err := lw.lowerExpr(a)
			if err != nil {
				return ir.Val{}, 0, err
			}
			aty := ir.IntArg(vt)
			if vt.IsFloat() {
				aty = ir.FloatArg()
			}
			irArgs = append(irArgs, ir.ArgVal{Ty: aty, Val: v})
		}
	}
	sret := lw.allocSret(ret)
	var dst *ir.Vreg
	if ret.Kind != ir.RetVoid && ret.Kind != ir.RetAgg {
		v := lw.freshVreg()
		dst = &v
	}
	lw.emit(&ir.Call{
		Dst:    dst,
		Ret:    ret,
		Callee: ir.IndirectCallee(calleeVal),
		Args:   irArgs,
		Sret:   sret,
	})
	v, t := lw.callResult(ret, dst, sret)
	return v, t, nil
}

// lastClassName resolves a `lastclass` default at parameter position i to the
// class name of the preceding argument: the named (class/union) type it is, or
// points to. Returns "" when there is no preceding argument or it is not a class.
func lastClassName(i int, args ast.Exprs, params []ast.Type) string {
	if i == 0 {
		return ""
	}
	var prev ast.Type
	if i-1 < len(args) && args[i-1] != nil && args[i-1].Ty != nil {
		prev = args[i-1].Ty
	} else if i-1 < len(params) {
		prev = params[i-1]
	}
	if p, ok := prev.(*ast.PtrType); ok {
		prev = p.Elem
	}
	if n, ok := prev.(*ast.NamedType); ok {
		return n.Name
	}
	return ""
}

func (lw *fnLowerer) lowerNamedCall(name string, args ast.Exprs, pos source.Pos) (ir.Val, ir.Ty, error) {
	_, isDefined := lw.defined[name]
	isPrim := !isDefined && isPrimitive(name)
	sig, hasSig := lw.sigs[name]
	ret := ir.VoidRet()
	if hasSig {
		ret = retOf(sig.ret, lw.layouts)
	}

	if isPrim {
		prim, ok := ir.PrimFromName(name)
		if !ok {
			return ir.Val{}, 0, lowerErrAt(pos, fmt.Sprintf("primitive %s not yet lowered", name))
		}
		var width *ir.Ty
		switch prim.Kind {
		case ir.PrimAtomicLoad, ir.PrimAtomicStore, ir.PrimAtomicAdd, ir.PrimAtomicSwap, ir.PrimAtomicCas:
			w := ir.TyI64
			if len(args) > 0 && args[0].Ty != nil {
				if e := derefTy(args[0].Ty); e != nil {
					if t, ok := scalarIRTy(e); ok {
						w = t
					}
				}
			}
			width = &w
		}
		vals := make([]ir.Val, 0, len(args))
		for _, a := range args {
			v, _, err := lw.lowerExpr(a)
			if err != nil {
				return ir.Val{}, 0, err
			}
			vals = append(vals, v)
		}
		var dst *ir.Vreg
		if ret.Kind != ir.RetVoid {
			v := lw.freshVreg()
			dst = &v
		}
		if name == "Exit" {
			lw.emitAtexitRun()
		}
		lw.emit(&ir.PrimInst{Dst: dst, Prim: prim, Args: vals, Width: width})
		if dst != nil {
			return ir.RegVal(*dst), retScalar(ret), nil
		}
		return ir.ImmIntVal(0), retScalar(ret), nil
	}

	isVarargs := hasSig && sig.varargs
	var params []ast.Type
	var paramNames []string
	var defaults []*ast.Expr
	if hasSig {
		params = sig.params
		paramNames = sig.paramNames
		defaults = sig.defaults
	}
	fixed := min(len(params), len(args))
	irArgs := make([]ir.ArgVal, 0, len(params)+2)

	// Resolve the declared (fixed) parameters. A supplied argument is lowered in the
	// caller's scope; a skipped (`F(,x)`) or omitted-trailing position is filled from
	// the parameter's default. Defaults are evaluated in a callee scope where the
	// other parameters are bound, so a default may reference them.
	resolved := make([]*ir.ArgVal, len(params))
	for i := 0; i < fixed; i++ {
		if args[i] == nil {
			continue // skipped: filled from the default below
		}
		arg, err := lw.lowerFixedArg(args[i], params[i], pos)
		if err != nil {
			return ir.Val{}, 0, err
		}
		a := arg
		resolved[i] = &a
	}
	needDefaults := false
	for i := range params {
		if resolved[i] == nil {
			needDefaults = true
			break
		}
	}
	if needDefaults {
		saved := lw.scopes
		lw.scopes = []map[string]varInfo{{}}
		for i := range params {
			if resolved[i] == nil {
				if i >= len(defaults) || defaults[i] == nil {
					lw.scopes = saved
					return ir.Val{}, 0, lowerErrAt(pos, "missing argument with no default")
				}
				dflt := defaults[i]
				// `lastclass` resolves, per call site, to the class-name string of the
				// preceding argument.
				if _, isLC := dflt.Kind.(*ast.LastClassExpr); isLC {
					synth := ast.NewExpr(&ast.StrLit{Value: lastClassName(i, args, params)}, dflt.Span)
					synth.Ty = &ast.PtrType{Elem: ast.PrimTypeU8}
					dflt = synth
				}
				arg, err := lw.lowerFixedArg(dflt, params[i], pos)
				if err != nil {
					lw.scopes = saved
					return ir.Val{}, 0, err
				}
				a := arg
				resolved[i] = &a
			}
			lw.bindParamValue(paramNames[i], params[i], *resolved[i])
		}
		lw.scopes = saved
	}
	for i := range params {
		irArgs = append(irArgs, *resolved[i])
	}

	var vbuf *ir.VarargBuf
	if isVarargs {
		varArgs := args[fixed:]
		nvar := uint32(len(varArgs))
		slot := lw.addSlot(maxU32(8*nvar, 8), 8, ir.SlotKindVarargBuf, "")
		buf := lw.slotAddr(slot, 0)
		for k, a := range varArgs {
			if a == nil {
				return ir.Val{}, 0, lowerErrAt(pos, "a skipped argument is not allowed in a variadic argument position")
			}
			v, vt, err := lw.lowerExpr(a)
			if err != nil {
				return ir.Val{}, 0, err
			}
			at := lw.offsetAddr(buf, uint32(k)*8)
			var sty ir.Ty
			sval := v
			switch {
			case vt.IsFloat():
				sty = ir.TyF64
			case vt == ir.TyPtr:
				sty = ir.TyPtr
			default:
				sty = ir.TyI64
				sval = lw.coerce(v, vt, ir.TyI64)
			}
			lw.emit(&ir.Store{Ty: sty, Addr: at, Val: sval})
		}
		irArgs = append(irArgs, ir.ArgVal{Ty: ir.IntArg(ir.TyI64), Val: ir.ImmIntVal(int64(nvar))})
		irArgs = append(irArgs, ir.ArgVal{Ty: ir.IntArg(ir.TyPtr), Val: buf})
		vbuf = &ir.VarargBuf{Slot: slot, Off: 0}
	} else if len(args) > fixed {
		return ir.Val{}, 0, lowerErrAt(pos, "too many arguments")
	}

	sret := lw.allocSret(ret)
	var dst *ir.Vreg
	if ret.Kind != ir.RetVoid && ret.Kind != ir.RetAgg {
		v := lw.freshVreg()
		dst = &v
	}
	count := uint32(len(args) - min(len(params), len(args)))
	lw.emit(&ir.Call{
		Dst:    dst,
		Ret:    ret,
		Callee: ir.DirectCallee(name),
		Args:   irArgs,
		Sret:   sret,
		Varargs: ir.VarargInfo{
			IsVarargs: isVarargs,
			Buf:       vbuf,
			Count:     count,
		},
	})
	v, t := lw.callResult(ret, dst, sret)
	return v, t, nil
}

func (lw *fnLowerer) callResult(ret ir.Ret, dst *ir.Vreg, sret *ir.Val) (ir.Val, ir.Ty) {
	if ret.Kind == ir.RetAgg {
		if sret != nil {
			return *sret, ir.TyPtr
		}
		return ir.ImmIntVal(0), ir.TyPtr
	}
	if dst != nil {
		return ir.RegVal(*dst), retScalar(ret)
	}
	return ir.ImmIntVal(0), retScalar(ret)
}

// ---- lvalues ----

func (lw *fnLowerer) lowerLvalue(e *ast.Expr) (lvalue, error) {
	switch k := e.Kind.(type) {
	case *ast.Ident:
		if info, ok := lw.lookup(k.Name); ok {
			astTy := info.ty
			switch info.place.kind {
			case placeSsa:
				if ast.IsAggregate(astTy) {
					addr := lw.readVariable(info.place.ssa, lw.cur)
					return lvalue{kind: lvMem, addr: addr, ast_: astTy}, nil
				}
				return lvalue{kind: lvSsa, id: info.place.ssa, ast_: astTy}, nil
			default: // placeMem
				addr := lw.slotAddr(info.place.mem, 0)
				return lvalue{kind: lvMem, addr: addr, ast_: astTy}, nil
			}
		}
		if g, ok := lw.globals[k.Name]; ok {
			addr := lw.globalAddr(g.gid, 0)
			return lvalue{kind: lvMem, addr: addr, ast_: g.ty}, nil
		}
		return lvalue{}, lowerErrAt(e.Span.Pos, "unknown identifier")
	case *ast.UnaryExpr:
		if k.Op != ast.UnOpDeref {
			return lvalue{}, lowerErrAt(e.Span.Pos, "expression is not an lvalue")
		}
		bt := k.Expr.Ty
		if bt == nil {
			bt = ast.PrimTypeI64
		}
		pointee := derefTy(bt)
		if pointee == nil {
			return lvalue{}, lowerErrAt(e.Span.Pos, "dereference of non-pointer")
		}
		addr, err := lw.lowerPtrValue(k.Expr)
		if err != nil {
			return lvalue{}, err
		}
		return lvalue{kind: lvMem, addr: addr, ast_: pointee}, nil
	case *ast.IndexExpr:
		bty := k.Base.Ty
		if bty == nil {
			bty = ast.PrimTypeI64
		}
		elem := derefTy(bty)
		if elem == nil {
			return lvalue{}, lowerErrAt(e.Span.Pos, "indexing a non-array/pointer")
		}
		baseAddr, err := lw.arrayOrPtrBase(k.Base)
		if err != nil {
			return lvalue{}, err
		}
		idx, it, err := lw.lowerExpr(k.Index)
		if err != nil {
			return lvalue{}, err
		}
		idx = lw.coerce(idx, it, ir.TyI64)
		stride := uint32(lw.layouts.StrideOf(elem))
		dst := lw.freshVreg()
		lw.emit(&ir.PtrAdd{Dst: dst, Base: baseAddr, Index: idx, Stride: stride})
		return lvalue{kind: lvMem, addr: ir.RegVal(dst), ast_: elem}, nil
	case *ast.MemberExpr:
		var baseAddr ir.Val
		var class string
		if k.Arrow {
			bty := k.Base.Ty
			if bty == nil {
				bty = ast.PrimTypeI64
			}
			inner := derefTy(bty)
			if inner == nil {
				return lvalue{}, lowerErrAt(e.Span.Pos, "-> on a non-pointer")
			}
			addr, err := lw.lowerPtrValue(k.Base)
			if err != nil {
				return lvalue{}, err
			}
			cn, err := className(inner)
			if err != nil {
				return lvalue{}, err
			}
			baseAddr, class = addr, cn
		} else {
			bty := k.Base.Ty
			if bty == nil {
				bty = ast.PrimTypeI64
			}
			addr, err := lw.lowerAggregateAddr(k.Base)
			if err != nil {
				return lvalue{}, err
			}
			cn, err := className(bty)
			if err != nil {
				return lvalue{}, err
			}
			baseAddr, class = addr, cn
		}
		off, ok := lw.layouts.OffsetOf(class, k.Field)
		if !ok {
			return lvalue{}, lowerErrAt(e.Span.Pos, "unknown field")
		}
		fty, ok := lw.fieldTy(class, k.Field)
		if !ok {
			return lvalue{}, lowerErrAt(e.Span.Pos, "unknown field")
		}
		addr := lw.offsetAddr(baseAddr, uint32(off))
		return lvalue{kind: lvMem, addr: addr, ast_: fty}, nil
	default:
		return lvalue{}, lowerErrAt(e.Span.Pos, "expression is not an lvalue")
	}
}

func (lw *fnLowerer) arrayOrPtrBase(base *ast.Expr) (ir.Val, error) {
	if _, ok := base.Ty.(*ast.ArrayType); ok {
		lv, err := lw.lowerLvalue(base)
		if err != nil {
			return ir.Val{}, err
		}
		addr, ok := lvalueAddr(lv)
		if !ok {
			return ir.Val{}, lowerErrAt(base.Span.Pos, "array has no address")
		}
		return addr, nil
	}
	return lw.lowerPtrValue(base)
}

func (lw *fnLowerer) lowerAggregateAddr(e *ast.Expr) (ir.Val, error) {
	switch e.Kind.(type) {
	case *ast.CallExpr:
		v, _, err := lw.lowerExpr(e)
		return v, err
	case *ast.InitList, *ast.DesignatedInit:
		ty := e.Ty
		if ty == nil {
			return ir.Val{}, lowerErrAt(e.Span.Pos, "untyped aggregate literal")
		}
		size := uint32(lw.layouts.SizeOf(ty))
		align := uint32(lw.layouts.AlignOf(ty))
		slot := lw.addSlot(size, align, ir.SlotKindTemp, "")
		addr := lw.slotAddr(slot, 0)
		lw.emit(&ir.MemZero{Dst: addr, Len: size})
		if err := lw.lowerInitInto(addr, ty, e); err != nil {
			return ir.Val{}, err
		}
		return addr, nil
	default:
		lv, err := lw.lowerLvalue(e)
		if err != nil {
			return ir.Val{}, err
		}
		addr, ok := lvalueAddr(lv)
		if !ok {
			return ir.Val{}, lowerErrAt(e.Span.Pos, "aggregate value has no address")
		}
		return addr, nil
	}
}

func (lw *fnLowerer) allocSret(ret ir.Ret) *ir.Val {
	if ret.Kind == ir.RetAgg {
		slot := lw.addSlot(ret.Size, ret.Align, ir.SlotKindSret, "")
		addr := lw.slotAddr(slot, 0)
		return &addr
	}
	return nil
}

func (lw *fnLowerer) bindParamValue(name string, ty ast.Type, arg ir.ArgVal) {
	if name == "" {
		return
	}
	if arg.Ty.Kind == ir.ArgTyAggAddr {
		return
	}
	id := lw.bindSSA(name, ty)
	lw.writeVariable(id, lw.cur, arg.Val)
}

func (lw *fnLowerer) lowerFixedArg(a *ast.Expr, pty ast.Type, pos source.Pos) (ir.ArgVal, error) {
	if _, ok := pty.(*ast.ArrayType); ok {
		addr, err := lw.lowerPtrValue(a)
		if err != nil {
			return ir.ArgVal{}, err
		}
		return ir.ArgVal{Ty: ir.IntArg(ir.TyPtr), Val: addr}, nil
	}
	if ast.IsAggregate(pty) {
		size := uint32(lw.layouts.SizeOf(pty))
		align := uint32(lw.layouts.AlignOf(pty))
		addr, err := lw.lowerAggregateAddr(a)
		if err != nil {
			return ir.ArgVal{}, err
		}
		return ir.ArgVal{Ty: ir.AggAddrArg(size, align), Val: addr}, nil
	}
	v, vt, err := lw.lowerExpr(a)
	if err != nil {
		return ir.ArgVal{}, err
	}
	pity, ok := scalarIRTy(pty)
	if !ok {
		return ir.ArgVal{}, lowerErrAt(pos, "non-scalar argument not lowered")
	}
	v = lw.coerce(v, vt, pity)
	aty := ir.IntArg(pity)
	if pity.IsFloat() {
		aty = ir.FloatArg()
	}
	return ir.ArgVal{Ty: aty, Val: v}, nil
}

func (lw *fnLowerer) loadLvalue(lv lvalue) (ir.Val, ir.Ty, error) {
	switch lv.kind {
	case lvSsa:
		ty, ok := scalarIRTy(lv.ast_)
		if !ok {
			ty = ir.TyI64
		}
		return lw.readVariable(lv.id, lw.cur), ty, nil
	default: // lvMem
		ty, ok := scalarIRTy(lv.ast_)
		if !ok {
			return ir.Val{}, 0, NewLowerError("load of an aggregate lvalue", source.Pos{})
		}
		dst := lw.freshVreg()
		lw.emit(&ir.Load{Dst: dst, Ty: ty, Addr: lv.addr})
		return ir.RegVal(dst), ty, nil
	}
}

func (lw *fnLowerer) storeLvalue(lv lvalue, val ir.Val) {
	switch lv.kind {
	case lvSsa:
		lw.writeVariable(lv.id, lw.cur, val)
	default: // lvMem
		ty, ok := scalarIRTy(lv.ast_)
		if !ok {
			ty = ir.TyI64
		}
		lw.emit(&ir.Store{Ty: ty, Addr: lv.addr, Val: val})
	}
}

// ---- coercion ----

func (lw *fnLowerer) coerce(val ir.Val, from, to ir.Ty) ir.Val {
	if from == to {
		return val
	}
	dst := lw.freshVreg()
	lw.emit(&ir.Cast{Dst: dst, To: to, From: from, Src: val})
	return ir.RegVal(dst)
}

func (lw *fnLowerer) coerceToAST(val ir.Val, from ir.Ty, to ast.Type) (ir.Val, error) {
	v, _, err := lw.coerceToASTTyped(val, from, to)
	return v, err
}

func (lw *fnLowerer) coerceToASTTyped(val ir.Val, from ir.Ty, to ast.Type) (ir.Val, ir.Ty, error) {
	irty, ok := scalarIRTy(to)
	if !ok {
		return ir.Val{}, 0, NewLowerError("coercion to a non-scalar type", source.Pos{})
	}
	return lw.coerce(val, from, irty), irty, nil
}

// ---- module-level helpers ----

func valPtr(v ir.Val) *ir.Val { return &v }

func isPrimitive(name string) bool {
	_, ok := ir.PrimFromName(name)
	return ok
}

func lvalueAddr(lv lvalue) (ir.Val, bool) {
	if lv.kind == lvMem {
		return lv.addr, true
	}
	return ir.Val{}, false
}

func retScalar(ret ir.Ret) ir.Ty {
	if ret.Kind == ir.RetScalar {
		return ret.Ty
	}
	return ir.TyI64
}

func derefTy(ty ast.Type) ast.Type {
	switch t := ty.(type) {
	case *ast.PtrType:
		return t.Elem
	case *ast.ArrayType:
		return t.Elem
	}
	return nil
}

func className(ty ast.Type) (string, error) {
	if n, ok := ty.(*ast.NamedType); ok {
		return n.Name, nil
	}
	return "", NewLowerError("member access on a non-class", source.Pos{})
}

func isPtrLike(e *ast.Expr) bool {
	switch e.Ty.(type) {
	case *ast.PtrType, *ast.ArrayType:
		return true
	}
	return false
}

func exprIsF64(e *ast.Expr) bool { return e.Ty == ast.PrimTypeF64 }

func promoted(lhs, rhs *ast.Expr) ir.Ty {
	if exprIsF64(lhs) || exprIsF64(rhs) {
		return ir.TyF64
	}
	return ir.TyI64
}

func typeSigned(ty ast.Type) bool {
	switch ty {
	case ast.PrimTypeI8, ast.PrimTypeI16, ast.PrimTypeI32, ast.PrimTypeI64:
		return true
	}
	return false
}

func exprSigned(e *ast.Expr) bool {
	if e.Ty == nil {
		return true
	}
	return typeSigned(e.Ty)
}

func signedLeft(lhs *ast.Expr) bool { return exprSigned(lhs) }

func signedRel(lhs, rhs *ast.Expr) bool { return exprSigned(lhs) && exprSigned(rhs) }

func cmpOp(op ast.BinOp) (ir.CmpOp, bool) {
	switch op {
	case ast.BinOpEq:
		return ir.CmpEq, true
	case ast.BinOpNe:
		return ir.CmpNe, true
	case ast.BinOpLt:
		return ir.CmpLt, true
	case ast.BinOpLe:
		return ir.CmpLe, true
	case ast.BinOpGt:
		return ir.CmpGt, true
	case ast.BinOpGe:
		return ir.CmpGe, true
	}
	return 0, false
}

func arithOp(op ast.BinOp) (ir.BinOp, bool) {
	switch op {
	case ast.BinOpAdd:
		return ir.BinAdd, true
	case ast.BinOpSub:
		return ir.BinSub, true
	case ast.BinOpMul:
		return ir.BinMul, true
	case ast.BinOpDiv:
		return ir.BinDiv, true
	case ast.BinOpMod:
		return ir.BinMod, true
	case ast.BinOpBitAnd:
		return ir.BinBitAnd, true
	case ast.BinOpBitOr:
		return ir.BinBitOr, true
	case ast.BinOpBitXor:
		return ir.BinBitXor, true
	case ast.BinOpShl:
		return ir.BinShl, true
	case ast.BinOpShr:
		return ir.BinShr, true
	}
	return 0, false
}

func compoundBinop(op ast.AssignOp) ast.BinOp {
	switch op {
	case ast.AssignOpAdd:
		return ast.BinOpAdd
	case ast.AssignOpSub:
		return ast.BinOpSub
	case ast.AssignOpMul:
		return ast.BinOpMul
	case ast.AssignOpDiv:
		return ast.BinOpDiv
	case ast.AssignOpMod:
		return ast.BinOpMod
	case ast.AssignOpBitAnd:
		return ast.BinOpBitAnd
	case ast.AssignOpBitOr:
		return ast.BinOpBitOr
	case ast.AssignOpBitXor:
		return ast.BinOpBitXor
	case ast.AssignOpShl:
		return ast.BinOpShl
	default: // AssignOpShr (AssignOpAssign is never compound)
		return ast.BinOpShr
	}
}

// collectAddrTaken collects the names whose address is taken (&name), which forces
// a scalar local out of SSA and into a frame slot. Conservative across shadowing.
func collectAddrTaken(s *ast.Stmt, out map[string]struct{}) {
	collectAddrTakenStmt(s, out)
}

func collectAddrTakenExpr(e *ast.Expr, out map[string]struct{}) {
	if e == nil { // a skipped call argument (`F(,x)`) has no node to walk
		return
	}
	switch k := e.Kind.(type) {
	case *ast.UnaryExpr:
		if k.Op == ast.UnOpAddrOf {
			if n, ok := k.Expr.Kind.(*ast.Ident); ok {
				out[n.Name] = struct{}{}
			}
		}
		collectAddrTakenExpr(k.Expr, out)
	case *ast.PostfixExpr:
		collectAddrTakenExpr(k.Expr, out)
	case *ast.CastExpr:
		collectAddrTakenExpr(k.Expr, out)
	case *ast.BinaryExpr:
		collectAddrTakenExpr(k.Lhs, out)
		collectAddrTakenExpr(k.Rhs, out)
	case *ast.AssignExpr:
		collectAddrTakenExpr(k.Target, out)
		collectAddrTakenExpr(k.Value, out)
	case *ast.CallExpr:
		collectAddrTakenExpr(k.Callee, out)
		for _, a := range k.Args {
			collectAddrTakenExpr(a, out)
		}
	case *ast.IndexExpr:
		collectAddrTakenExpr(k.Base, out)
		collectAddrTakenExpr(k.Index, out)
	case *ast.MemberExpr:
		collectAddrTakenExpr(k.Base, out)
	case *ast.InitList:
		for _, x := range k.Elems {
			collectAddrTakenExpr(x, out)
		}
	case *ast.CommaExpr:
		for _, x := range k.Exprs {
			collectAddrTakenExpr(x, out)
		}
	case *ast.DesignatedInit:
		for _, f := range k.Fields {
			collectAddrTakenExpr(f.Value, out)
		}
	}
}

func collectAddrTakenStmt(s *ast.Stmt, out map[string]struct{}) {
	switch k := s.Kind.(type) {
	case *ast.ExprStmt:
		collectAddrTakenExpr(k.Expr, out)
	case *ast.ThrowStmt:
		if k.Value != nil {
			collectAddrTakenExpr(k.Value, out)
		}
	case *ast.VarDecl:
		for i := range k.Decls {
			if k.Decls[i].Init != nil {
				collectAddrTakenExpr(k.Decls[i].Init, out)
			}
		}
	case *ast.BlockStmt:
		for _, st := range k.Stmts {
			collectAddrTakenStmt(st, out)
		}
	case *ast.LockStmt:
		for _, st := range k.Body {
			collectAddrTakenStmt(st, out)
		}
	case *ast.IfStmt:
		collectAddrTakenExpr(k.Cond, out)
		collectAddrTakenStmt(k.Then, out)
		if k.Else != nil {
			collectAddrTakenStmt(k.Else, out)
		}
	case *ast.WhileStmt:
		collectAddrTakenExpr(k.Cond, out)
		collectAddrTakenStmt(k.Body, out)
	case *ast.SwitchStmt:
		collectAddrTakenExpr(k.Cond, out)
		collectAddrTakenStmt(k.Body, out)
	case *ast.DoWhileStmt:
		collectAddrTakenStmt(k.Body, out)
		collectAddrTakenExpr(k.Cond, out)
	case *ast.ForStmt:
		if k.Init != nil {
			collectAddrTakenStmt(k.Init, out)
		}
		if k.Cond != nil {
			collectAddrTakenExpr(k.Cond, out)
		}
		if k.Step != nil {
			collectAddrTakenExpr(k.Step, out)
		}
		collectAddrTakenStmt(k.Body, out)
	case *ast.CaseStmt:
		if k.Lo != nil {
			collectAddrTakenExpr(k.Lo, out)
		}
		if k.Hi != nil {
			collectAddrTakenExpr(k.Hi, out)
		}
	case *ast.ReturnStmt:
		if k.Value != nil {
			collectAddrTakenExpr(k.Value, out)
		}
	case *ast.TryStmt:
		for _, st := range k.Body {
			collectAddrTakenStmt(st, out)
		}
		for _, st := range k.Handler {
			collectAddrTakenStmt(st, out)
		}
	}
}

// scalarIRTy maps a scalar AST type to its IR machine type, false for aggregates.
func scalarIRTy(ty ast.Type) (ir.Ty, bool) {
	switch t := ty.(type) {
	case ast.PrimType:
		switch t {
		case ast.PrimTypeI8:
			return ir.TyI8, true
		case ast.PrimTypeU8:
			return ir.TyU8, true
		case ast.PrimTypeI16:
			return ir.TyI16, true
		case ast.PrimTypeU16:
			return ir.TyU16, true
		case ast.PrimTypeI32:
			return ir.TyI32, true
		case ast.PrimTypeU32:
			return ir.TyU32, true
		case ast.PrimTypeI64:
			return ir.TyI64, true
		case ast.PrimTypeU64:
			return ir.TyU64, true
		case ast.PrimTypeF64:
			return ir.TyF64, true
		}
		return 0, false // U0
	case *ast.PtrType, *ast.FuncPtrType:
		return ir.TyPtr, true
	default:
		return 0, false
	}
}

// retOf maps a function's AST return type to its IR return ABI.
func retOf(ty ast.Type, layouts *ast.Layouts) ir.Ret {
	if ast.IsVoid(ty) {
		return ir.VoidRet()
	}
	switch ty.(type) {
	case *ast.NamedType, *ast.ArrayType:
		return ir.AggRet(uint32(layouts.SizeOf(ty)), uint32(layouts.AlignOf(ty)))
	}
	if t, ok := scalarIRTy(ty); ok {
		return ir.ScalarRet(t)
	}
	return ir.VoidRet()
}
