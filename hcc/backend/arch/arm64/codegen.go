package arm64

import (
	"fmt"

	"github.com/adam-soph/solomon/hcc/ast"
	"github.com/adam-soph/solomon/hcc/backend/macho"
	"github.com/adam-soph/solomon/hcc/backend/ssa"
	"github.com/adam-soph/solomon/hcc/ir"
)

// Scratch registers used within a single instruction's expansion. Nothing of
// value lives in these across instruction boundaries, so they are free to clobber.
const (
	rA = X9  // first operand / result
	rB = X10 // second operand
	rC = X11 // third scratch
)

// Compile turns a lowered ir.Program into a finished Mach-O image for
// arm64-darwin. ident is the code-signing identifier (the output base name).
func Compile(p *ir.Program, ident string) (*macho.Image, error) {
	pg := &prog{
		ir:           p,
		asm:          &Asm{},
		importIdx:    map[string]int{},
		funcOff:      map[string]int{},
		fsGlobalOff:  -1,
		throwFlagOff: -1,
	}
	pg.detectExceptions()
	pg.layoutStrings()
	pg.layoutGlobals()

	// The entry trampoline is first so the image entry offset is 0. It calls the
	// synthesized @entry, then returns 0 (dyld turns that into exit(0)).
	pg.emitTrampoline()
	if pg.usesErrno {
		pg.emitErrnoHelper()
	}

	for i := range p.Funcs {
		f := ssa.Deconstruct(&p.Funcs[i])
		pg.funcOff[f.Name] = pg.asm.Len()
		fg := &funcGen{pg: pg, f: f, blockStart: map[ir.BlockId]int{}}
		fg.emit()
		if fg.err != nil {
			return nil, fmt.Errorf("codegen %s: %w", f.Name, fg.err)
		}
	}

	if err := pg.resolveTextRelocs(); err != nil {
		return nil, err
	}
	return &macho.Image{
		Ident:   ident,
		Text:    pg.asm.Code(),
		Entry:   0,
		CStr:    pg.cstr,
		Data:    pg.data,
		Imports: pg.imports,
		Relocs:  pg.asm.Relocs(),
	}, nil
}

// prog is the program-wide code-generation state.
type prog struct {
	ir     *ir.Program
	asm    *Asm
	cstr   []byte
	strOff []int

	data      []byte
	globalOff []int

	imports   []string
	importIdx map[string]int

	funcOff    map[string]int // function name -> text byte offset
	textRelocs []textReloc    // function-name references resolved after layout

	// Exception support. usesExc is set when the program throws anywhere; the
	// throw flag is a reserved __data cell read after each call to detect an
	// in-flight throw, and Fs (a KTask*) is seeded to a zeroed heap region so the
	// catch machinery can read Fs->except_ch.
	usesExc      bool
	throwFlagOff int
	fsGlobalOff  int
	ktaskSize    int

	// Synchronous threads (the oracle runs a spawned body immediately and stashes
	// its result for Join). A reserved __data table maps a handle to its result.
	usesThreads      bool
	threadCounterOff int
	threadTableOff   int

	// usesErrno is set when the program uses a filesystem primitive whose failure
	// the oracle reports as a negative, Linux-normalized errno (so the backend must
	// translate libSystem's -1 + errno the same way).
	usesErrno bool
}

// errnoFixupName is the synthesized helper that turns a libSystem -1/errno into the
// oracle's -normErrno(errno) convention.
const errnoFixupName = "@errno_fixup"

// darwinErrnoRemap mirrors the oracle's darwinToLinuxErrno: the few codes whose
// Darwin and Linux numbering differ. Everything else already agrees.
var darwinErrnoRemap = [...][2]int64{
	{35, 11}, // EAGAIN/EWOULDBLOCK
	{11, 35}, // EDEADLK
	{63, 36}, // ENAMETOOLONG
	{62, 40}, // ELOOP
	{66, 39}, // ENOTEMPTY
}

// maxThreads bounds the synchronous-thread result table.
const maxThreads = 1024

// detectExceptions records whether any function uses try/throw and, if so, the
// Fs global and KTask size needed to seed the task context at startup.
func (pg *prog) detectExceptions() {
	for fi := range pg.ir.Funcs {
		for bi := range pg.ir.Funcs[fi].Blocks {
			for _, inst := range pg.ir.Funcs[fi].Blocks[bi].Insts {
				switch inst.(type) {
				case *ir.TryBegin, *ir.TryEnd:
					pg.usesExc = true
				}
			}
			for _, inst := range pg.ir.Funcs[fi].Blocks[bi].Insts {
				if p, ok := inst.(*ir.PrimInst); ok {
					switch p.Prim.Kind {
					case ir.PrimThread, ir.PrimJoin:
						pg.usesThreads = true
					case ir.PrimOpen, ir.PrimClose, ir.PrimLSeek, ir.PrimRemove,
						ir.PrimRename, ir.PrimMkdir, ir.PrimChdir:
						pg.usesErrno = true
					}
				}
			}
			switch pg.ir.Funcs[fi].Blocks[bi].Term.(type) {
			case *ir.Throw, *ir.Rethrow:
				pg.usesExc = true
			}
		}
	}
	if !pg.usesExc {
		return
	}
	if pg.ir.Layouts != nil {
		pg.ktaskSize = int(pg.ir.Layouts.SizeOf(&ast.NamedType{Name: "KTask"}))
	}
	if pg.ktaskSize < 8 {
		pg.ktaskSize = 8
	}
}

// nTryIn counts the try regions (TryBegin instructions) in f.
func nTryIn(f *ir.Func) int {
	n := 0
	for bi := range f.Blocks {
		for _, inst := range f.Blocks[bi].Insts {
			if _, ok := inst.(*ir.TryBegin); ok {
				n++
			}
		}
	}
	return n
}

// textReloc is a relocation whose target is a function resolved by name once all
// functions have been laid out.
type textReloc struct {
	at   int
	kind macho.RelocKind
	name string
	off  int64
}

func (pg *prog) layoutStrings() {
	pg.strOff = make([]int, len(pg.ir.Strings))
	for i, s := range pg.ir.Strings {
		pg.strOff[i] = len(pg.cstr)
		pg.cstr = append(pg.cstr, s...)
	}
}

func (pg *prog) layoutGlobals() {
	pg.globalOff = make([]int, len(pg.ir.Globals))
	cur := 0
	for i, g := range pg.ir.Globals {
		cur = alignUp(cur, int(g.Align))
		pg.globalOff[i] = cur
		cur += int(g.Size)
		if g.Name == "Fs" {
			pg.fsGlobalOff = pg.globalOff[i]
		}
	}
	if pg.usesExc {
		cur = alignUp(cur, 8)
		pg.throwFlagOff = cur
		cur += 8
	}
	if pg.usesThreads {
		cur = alignUp(cur, 8)
		pg.threadCounterOff = cur
		cur += 8
		pg.threadTableOff = cur
		cur += maxThreads * 8
	}
	pg.data = make([]byte, cur) // zero-initialized (BSS); @entry stores any inits
}

func (pg *prog) importIndex(sym string) int {
	if i, ok := pg.importIdx[sym]; ok {
		return i
	}
	i := len(pg.imports)
	pg.imports = append(pg.imports, sym)
	pg.importIdx[sym] = i
	return i
}

// emitTrampoline emits `_main`: save frame, seed the task context, call @entry,
// then return 0 (which dyld turns into exit(0)).
func (pg *prog) emitTrampoline() {
	a := pg.asm
	a.emit(encStpPre(FP, LR, SP, -16))
	a.emit(encAddImm(true, FP, SP, 0))

	// dyld calls main(argc, argv, envp): x0/x1/x2. Seed the argc/argv/envp globals
	// (when the program uses them) before anything clobbers those registers.
	pg.seedCommandLine()

	// Seed Fs with a zeroed KTask (calloc(1, sizeof(KTask))) so try/throw/catch can
	// read Fs->except_ch, mirroring the oracle's freshMem.
	if pg.usesExc && pg.fsGlobalOff >= 0 {
		a.MovImm(X0, 1)
		a.MovImm(X1, uint64(pg.ktaskSize))
		a.CallImport(pg.importIndex("_calloc"))
		a.LeaData(IP0, int64(pg.fsGlobalOff))
		a.emit(encStr64(X0, IP0, 0))
	}

	at := a.emit(encBl())
	pg.textRelocs = append(pg.textRelocs, textReloc{at: at, kind: macho.RelocARM64Branch26, name: ir.ENTRY})
	a.emit(encMovz(false, X0, 0, 0)) // mov w0, #0
	a.emit(encLdpPost(FP, LR, SP, 16))
	a.emit(encRet())
}

// emitErrnoHelper emits @errno_fixup(x0) = (x0 >= 0) ? x0 : -normErrno(errno),
// matching the oracle's failure convention for filesystem primitives. errno is
// read via libSystem's __error() and the few differing codes are remapped.
func (pg *prog) emitErrnoHelper() {
	a := pg.asm
	pg.funcOff[errnoFixupName] = a.Len()
	a.emit(encStpPre(FP, LR, SP, -16))
	a.emit(encAddImm(true, FP, SP, 0))
	a.emit(encSubsReg(true, XZR, X0, XZR)) // cmp x0, #0
	br := a.emit(encBcond(condGE))         // x0 >= 0 -> success (skip)
	a.CallImport(pg.importIndex("___error"))
	a.emit(encLdrsw(X0, X0, 0)) // errno
	for _, p := range darwinErrnoRemap {
		a.MovImm(X1, uint64(p[0]))
		a.emit(encSubsReg(true, XZR, X0, X1)) // cmp errno, darwin
		a.MovImm(X1, uint64(p[1]))
		a.emit(encCsel(true, X0, X1, X0, condEQ)) // errno = (==darwin)? linux : errno
	}
	a.emit(encSubReg(true, X0, XZR, X0)) // x0 = -errno
	// Patch the success branch to the shared epilogue below.
	tgt := a.Len()
	a.setWordAt(br, setImm19(a.wordAt(br), int32((tgt-br)/4)))
	a.emit(encLdpPost(FP, LR, SP, 16))
	a.emit(encRet())
}

// globalByName returns the __data offset of a named global, if present.
func (pg *prog) globalByName(name string) (int, bool) {
	for i := range pg.ir.Globals {
		if pg.ir.Globals[i].Name == name {
			return pg.globalOff[i], true
		}
	}
	return 0, false
}

// seedCommandLine stores the kernel-supplied argc/argv/envp (x0/x1/x2 at main
// entry) into the program's argc/argv/envp globals, matching the oracle's
// seedCommandLine. The envp comes straight from the real process environment, as
// the oracle's does.
func (pg *prog) seedCommandLine() {
	a := pg.asm
	seed := func(name string, reg Reg) {
		if off, ok := pg.globalByName(name); ok {
			a.LeaData(IP0, int64(off))
			a.emit(encStr64(reg, IP0, 0))
		}
	}
	seed("argc", X0)
	seed("argv", X1)
	seed("envp", X2)
}

func (pg *prog) resolveTextRelocs() error {
	for _, tr := range pg.textRelocs {
		off, ok := pg.funcOff[tr.name]
		if !ok {
			return fmt.Errorf("undefined function %q", tr.name)
		}
		pg.asm.relocs = append(pg.asm.relocs, macho.Reloc{
			At:   uint32(tr.at),
			Kind: tr.kind,
			Ref:  macho.RefText,
			Off:  int64(off) + tr.off,
		})
	}
	return nil
}

// funcGen is the per-function code-generation state.
type funcGen struct {
	pg         *prog
	f          *ir.Func
	frame      frame
	outArgs    int
	blockStart map[ir.BlockId]int
	fixups     []branchFixup
	order      []ir.BlockId
	orderPos   map[ir.BlockId]int
	curBlock   ir.BlockId
	nTry       int

	// Global register allocation.
	alloc      *allocation
	class      map[ir.Vreg]bool // vreg -> is-float
	pend       []pendStore      // spilled-def stores flushed at endInst
	calleeOff  int              // frame offset of the callee-saved spill area
	calleeRegs []calleeSlot     // used callee-saved registers and their slots

	err error
}

// pendStore is a deferred write of a spilled vreg's value (sitting in a scratch
// register) back to its home slot, performed at endInst.
type pendStore struct {
	reg   Reg
	off   int
	float bool
}

// calleeSlot pairs a used callee-saved register with the frame slot that
// preserves it across the function.
type calleeSlot struct {
	reg   Reg
	off   int
	float bool
}

type fixKind int

const (
	fixB26    fixKind = iota // unconditional B (imm26)
	fixCond19                // B.cond / CBZ / CBNZ (imm19)
	fixAdr21                 // ADR (imm21 byte offset)
)

type branchFixup struct {
	at     int
	target ir.BlockId
	kind   fixKind
}

// Sentinel block ids for the per-function exception dispatch tail.
const (
	dispatchTarget  = ir.BlockId(0xffffffff)
	propagateTarget = ir.BlockId(0xfffffffe)
)

func (fg *funcGen) fail(format string, args ...any) {
	if fg.err == nil {
		fg.err = fmt.Errorf(format, args...)
	}
}

func (fg *funcGen) emit() {
	a := fg.pg.asm
	fg.outArgs = fg.outArgsScan()
	fg.nTry = nTryIn(fg.f)
	fg.class = vregClasses(fg.f)
	fg.alloc = linearScan(fg.f)
	fg.frame = buildFrame(fg.f, fg.outArgs, fg.nTry, len(fg.alloc.usedCalleeI)+len(fg.alloc.usedCalleeF))
	fg.setupCalleeSlots()
	fg.computeOrder()

	a.Prologue(int32(fg.frame.size))
	fg.saveCallee()
	fg.loadParams()
	if fg.nTry > 0 {
		// Initialize the landing-pad stack count to zero.
		fg.storeSlot(XZR, fg.frame.tryCountOff)
	}

	for _, bid := range fg.order {
		fg.curBlock = bid
		fg.blockStart[bid] = a.Len()
		b := fg.block(bid)
		for _, inst := range b.Insts {
			fg.emitInst(inst) // each instruction ends with endInst()
			if fg.err != nil {
				return
			}
		}
		fg.emitTerm(b.Term)
		if fg.err != nil {
			return
		}
	}
	fg.emitDispatchTail()
	fg.patchBranches()
}

// ---- allocation-aware value access ----

func (fg *funcGen) assigned(v ir.Vreg) (Reg, bool) { return fg.alloc.of(v) }

// readInto forces operand v into a specific integer register dst (an ABI slot or
// return register). A float-class value is moved as raw bits.
func (fg *funcGen) readInto(v ir.Val, dst Reg) {
	a := fg.pg.asm
	if v.Kind == ir.ValReg {
		if r, ok := fg.assigned(v.Reg); ok {
			if fg.class[v.Reg] {
				a.emit(encFmovToX(dst, r)) // float bits -> integer register
			} else if r != dst {
				a.emit(encAddImm(true, dst, r, 0)) // mov dst, r
			}
			return
		}
		fg.loadSlot(dst, fg.frame.vreg(v.Reg))
		return
	}
	fg.loadVal(v, dst) // immediate
}

// readIntoF forces operand v into a specific double register dst.
func (fg *funcGen) readIntoF(v ir.Val, dst Reg) {
	a := fg.pg.asm
	if v.Kind == ir.ValReg {
		if r, ok := fg.assigned(v.Reg); ok {
			if r != dst {
				a.emit(encFmovD(dst, r))
			}
			return
		}
		fg.loadSlotF(dst, fg.frame.vreg(v.Reg))
		return
	}
	fg.loadValF(v, dst) // immediate
}

// useInto returns the integer register holding operand v: its assigned register
// if it has one, otherwise scratch loaded from the slot (or a materialized imm).
func (fg *funcGen) useInto(v ir.Val, scratch Reg) Reg {
	if v.Kind == ir.ValReg && !fg.class[v.Reg] {
		if r, ok := fg.assigned(v.Reg); ok {
			return r
		}
	}
	fg.readInto(v, scratch)
	return scratch
}

// useIntoF returns the double register holding operand v.
func (fg *funcGen) useIntoF(v ir.Val, scratch Reg) Reg {
	if v.Kind == ir.ValReg && fg.class[v.Reg] {
		if r, ok := fg.assigned(v.Reg); ok {
			return r
		}
	}
	fg.readIntoF(v, scratch)
	return scratch
}

// defInto returns the integer register to compute vreg v into: its assigned
// register, or scratch (whose value is written back to the slot at endInst).
func (fg *funcGen) defInto(v ir.Vreg, scratch Reg) Reg {
	if r, ok := fg.assigned(v); ok {
		return r
	}
	fg.pend = append(fg.pend, pendStore{reg: scratch, off: fg.frame.vreg(v)})
	return scratch
}

// defIntoF is defInto for a double result.
func (fg *funcGen) defIntoF(v ir.Vreg, scratch Reg) Reg {
	if r, ok := fg.assigned(v); ok {
		return r
	}
	fg.pend = append(fg.pend, pendStore{reg: scratch, off: fg.frame.vreg(v), float: true})
	return scratch
}

// writeFrom stores a value sitting in src into vreg v's home (assigned register
// or slot). Used for call/primitive results.
func (fg *funcGen) writeFrom(v ir.Vreg, src Reg) {
	if r, ok := fg.assigned(v); ok {
		if r != src {
			fg.pg.asm.emit(encAddImm(true, r, src, 0))
		}
		return
	}
	fg.storeSlot(src, fg.frame.vreg(v))
}

func (fg *funcGen) writeFromF(v ir.Vreg, src Reg) {
	if r, ok := fg.assigned(v); ok {
		if r != src {
			fg.pg.asm.emit(encFmovD(r, src))
		}
		return
	}
	fg.storeSlotF(src, fg.frame.vreg(v))
}

// endInst writes back any spilled definitions computed this instruction.
func (fg *funcGen) endInst() {
	for _, p := range fg.pend {
		if p.float {
			fg.storeSlotF(p.reg, p.off)
		} else {
			fg.storeSlot(p.reg, p.off)
		}
	}
	fg.pend = fg.pend[:0]
}

// spillArgSources writes any assigned argument-source vregs back to their slots,
// so a call/primitive can marshal every argument from its slot and sidestep
// source/destination register hazards.
func (fg *funcGen) spillArgSources(vals ...ir.Val) {
	for _, v := range vals {
		if v.Kind != ir.ValReg {
			continue
		}
		if r, ok := fg.assigned(v.Reg); ok {
			if fg.class[v.Reg] {
				fg.storeSlotF(r, fg.frame.vreg(v.Reg))
			} else {
				fg.storeSlot(r, fg.frame.vreg(v.Reg))
			}
		}
	}
}

// ---- callee-saved registers and parameters ----

func (fg *funcGen) setupCalleeSlots() {
	off := fg.frame.calleeOff
	for _, r := range fg.alloc.usedCalleeI {
		fg.calleeRegs = append(fg.calleeRegs, calleeSlot{reg: r, off: off})
		off += 8
	}
	for _, r := range fg.alloc.usedCalleeF {
		fg.calleeRegs = append(fg.calleeRegs, calleeSlot{reg: r, off: off, float: true})
		off += 8
	}
}

func (fg *funcGen) saveCallee() {
	for _, c := range fg.calleeRegs {
		if c.float {
			fg.storeSlotF(c.reg, c.off)
		} else {
			fg.storeSlot(c.reg, c.off)
		}
	}
}

// emitEpilogue restores callee-saved registers and tears down the frame. Used by
// every return path (RetTerm and the exception propagate tail).
func (fg *funcGen) emitEpilogue() {
	for _, c := range fg.calleeRegs {
		if c.float {
			fg.loadSlotF(c.reg, c.off)
		} else {
			fg.loadSlot(c.reg, c.off)
		}
	}
	fg.pg.asm.Epilogue(int32(fg.frame.size))
}

// loadParams delivers incoming parameters (in arg registers, or on the stack) to
// their assigned registers or home slots. Each is routed through its slot to
// avoid register hazards: all params are stored to slots, then the
// register-assigned ones are loaded into their registers.
func (fg *funcGen) loadParams() {
	tys := make([]ir.ArgTy, len(fg.f.Params))
	for i, p := range fg.f.Params {
		tys[i] = p.Ty
	}
	locs, _ := classifyArgs(tys)
	a := fg.pg.asm
	for i, p := range fg.f.Params {
		loc := locs[i]
		off := fg.frame.vreg(p.Vreg)
		if loc.inReg {
			if loc.isFloat {
				fg.storeSlotF(loc.reg, off)
			} else {
				fg.storeSlot(loc.reg, off)
			}
		} else {
			incoming := fg.frame.size + 16 + loc.stackOff
			fg.loadSlot(IP0, incoming)
			fg.storeSlot(IP0, off)
		}
	}
	// Now move register-assigned params from their slots into their registers.
	_ = a
	for _, p := range fg.f.Params {
		if r, ok := fg.assigned(p.Vreg); ok {
			if fg.class[p.Vreg] {
				fg.loadSlotF(r, fg.frame.vreg(p.Vreg))
			} else {
				fg.loadSlot(r, fg.frame.vreg(p.Vreg))
			}
		}
	}
}

// emitDispatchTail emits the per-function exception dispatcher: on an in-flight
// throw it transfers to the innermost active landing pad, or, if none is active
// in this frame, returns to propagate the throw to the caller.
func (fg *funcGen) emitDispatchTail() {
	if !fg.pg.usesExc {
		return
	}
	a := fg.pg.asm
	fg.blockStart[dispatchTarget] = a.Len()
	if fg.nTry > 0 {
		// if (count == 0) goto propagate;
		fg.loadSlot(rA, fg.frame.tryCountOff)
		at := a.emit(encCbz(true, rA))
		fg.fixups = append(fg.fixups, branchFixup{at: at, target: propagateTarget, kind: fixCond19})
		// count--; pad = padArray[count];
		a.emit(encSubImm(true, rA, rA, 1))
		fg.storeSlot(rA, fg.frame.tryCountOff)
		fg.addSP(rC, fg.frame.tryArrayOff)
		a.emit(encAddRegLsl(rC, rC, rA, 3))
		a.emit(encLdr64(rB, rC, 0))
		// throwFlag = 0 (the throw is now handled);
		a.LeaData(rA, int64(fg.pg.throwFlagOff))
		a.emit(encStr64(XZR, rA, 0))
		a.emit(encBr(rB))
	}
	fg.blockStart[propagateTarget] = a.Len()
	fg.emitEpilogue()
}

func (fg *funcGen) block(id ir.BlockId) *ir.Block {
	for i := range fg.f.Blocks {
		if fg.f.Blocks[i].ID == id {
			return &fg.f.Blocks[i]
		}
	}
	fg.fail("unknown block %d", id)
	return &ir.Block{}
}

// computeOrder lays the entry block first, then the rest in array order.
func (fg *funcGen) computeOrder() {
	fg.order = make([]ir.BlockId, 0, len(fg.f.Blocks))
	fg.orderPos = map[ir.BlockId]int{}
	fg.order = append(fg.order, fg.f.Entry)
	for i := range fg.f.Blocks {
		if fg.f.Blocks[i].ID != fg.f.Entry {
			fg.order = append(fg.order, fg.f.Blocks[i].ID)
		}
	}
	for i, b := range fg.order {
		fg.orderPos[b] = i
	}
}

// outArgsScan finds the largest outgoing stack-argument area any call needs.
func (fg *funcGen) outArgsScan() int {
	max := 0
	for i := range fg.f.Blocks {
		for _, inst := range fg.f.Blocks[i].Insts {
			switch c := inst.(type) {
			case *ir.Call:
				tys := make([]ir.ArgTy, len(c.Args))
				for k, a := range c.Args {
					tys[k] = a.Ty
				}
				startInt := 0
				if c.Sret != nil {
					startInt = 1
				}
				if _, sb := classifyArgsFrom(tys, startInt); sb > max {
					max = sb
				}
			case *ir.PrimInst:
				// open(2)'s variadic mode argument is passed at [sp,#0].
				if c.Prim.Kind == ir.PrimOpen && max < 8 {
					max = 8
				}
			}
		}
	}
	return max
}

// ---- value movement ----

func is64(t ir.Ty) bool { return t.Size() == 8 }

// Float scratch registers (d16/d17 are caller-saved, never argument or
// callee-saved registers, so they are safe within one instruction's expansion).
const (
	fA = Reg(16)
	fB = Reg(17)
)

// loadVal materializes operand v's raw 64 bits into integer register into. This
// works for floats too (the bits are simply copied), which is what slot copies,
// stores, and stack arguments need.
func (fg *funcGen) loadVal(v ir.Val, into Reg) {
	switch v.Kind {
	case ir.ValReg:
		fg.loadSlot(into, fg.frame.vreg(v.Reg))
	case ir.ValImmInt:
		fg.pg.asm.MovImm(into, uint64(v.Int))
	case ir.ValImmF64:
		fg.pg.asm.MovImm(into, v.Bits)
	}
}

// loadValF materializes operand v into double register dn. For an immediate it
// uses x9 as a transient (never a pooled register).
func (fg *funcGen) loadValF(v ir.Val, dn Reg) {
	a := fg.pg.asm
	switch v.Kind {
	case ir.ValReg:
		fg.loadSlotF(dn, fg.frame.vreg(v.Reg))
	case ir.ValImmF64:
		a.MovImm(rA, v.Bits)
		a.emit(encFmovToD(dn, rA))
	case ir.ValImmInt:
		a.MovImm(rA, uint64(v.Int))
		a.emit(encFmovToD(dn, rA))
	}
}

// storeVregF stores double register dn into dst's slot.
func (fg *funcGen) storeVregF(dst ir.Vreg, dn Reg) { fg.storeSlotF(dn, fg.frame.vreg(dst)) }

func (fg *funcGen) loadSlot(rd Reg, off int) {
	a := fg.pg.asm
	if off%8 == 0 && off/8 < 4096 {
		a.emit(encLdr64(rd, SP, uint32(off/8)))
		return
	}
	fg.addSP(IP1, off)
	a.emit(encLdr64(rd, IP1, 0))
}

func (fg *funcGen) storeSlot(rs Reg, off int) {
	a := fg.pg.asm
	if off%8 == 0 && off/8 < 4096 {
		a.emit(encStr64(rs, SP, uint32(off/8)))
		return
	}
	fg.addSP(IP1, off)
	a.emit(encStr64(rs, IP1, 0))
}

func (fg *funcGen) storeVreg(dst ir.Vreg, from Reg) { fg.storeSlot(from, fg.frame.vreg(dst)) }

// loadSlotF / storeSlotF are the floating-point slot accessors used by the fp
// register bank.
func (fg *funcGen) loadSlotF(rd Reg, off int) {
	a := fg.pg.asm
	if off%8 == 0 && off/8 < 4096 {
		a.emit(encLdrD(rd, SP, uint32(off/8)))
		return
	}
	fg.addSP(IP1, off)
	a.emit(encLdrD(rd, IP1, 0))
}

func (fg *funcGen) storeSlotF(rs Reg, off int) {
	a := fg.pg.asm
	if off%8 == 0 && off/8 < 4096 {
		a.emit(encStrD(rs, SP, uint32(off/8)))
		return
	}
	fg.addSP(IP1, off)
	a.emit(encStrD(rs, IP1, 0))
}

// loadWidth loads *(ty *)addr into dst, sign/zero-extending to 64 bits per ty.
func (fg *funcGen) loadWidth(dst, addr Reg, ty ir.Ty) {
	a := fg.pg.asm
	switch ty {
	case ir.TyI8:
		a.emit(encLdrsb64(dst, addr, 0))
	case ir.TyU8:
		a.emit(encLdrb(dst, addr, 0))
	case ir.TyI16:
		a.emit(encLdrsh64(dst, addr, 0))
	case ir.TyU16:
		a.emit(encLdrh(dst, addr, 0))
	case ir.TyI32:
		a.emit(encLdrsw(dst, addr, 0))
	case ir.TyU32:
		a.emit(encLdrw(dst, addr, 0))
	default:
		a.emit(encLdr64(dst, addr, 0))
	}
}

// storeWidth stores the low ty bytes of val to addr.
func (fg *funcGen) storeWidth(val, addr Reg, ty ir.Ty) {
	a := fg.pg.asm
	switch ty.Size() {
	case 1:
		a.emit(encStrb(val, addr, 0))
	case 2:
		a.emit(encStrh(val, addr, 0))
	case 4:
		a.emit(encStrw(val, addr, 0))
	default:
		a.emit(encStr64(val, addr, 0))
	}
}

// addSP computes SP+off into rd.
func (fg *funcGen) addSP(rd Reg, off int) {
	a := fg.pg.asm
	if off >= 0 && off < 4096 {
		a.emit(encAddImm(true, rd, SP, uint32(off)))
		return
	}
	a.MovImm(rd, uint64(off))
	a.emit(encAddReg(true, rd, SP, rd))
}

// normalizeInto writes src, presented at width t (sign/zero-extended to 64 bits
// to match how the IR's loads deliver values), into dst.
func (fg *funcGen) normalizeInto(dst, src Reg, t ir.Ty) {
	a := fg.pg.asm
	switch t {
	case ir.TyI8:
		a.emit(encSxtb(dst, src))
	case ir.TyU8:
		a.emit(encUxtb(dst, src))
	case ir.TyI16:
		a.emit(encSxth(dst, src))
	case ir.TyU16:
		a.emit(encUxth(dst, src))
	case ir.TyI32:
		a.emit(encSxtw(dst, src))
	case ir.TyU32:
		a.emit(encOrrReg(false, dst, XZR, src)) // mov Wd, Ws — zero-extends into Xd
	default:
		if dst != src {
			a.emit(encAddImm(true, dst, src, 0)) // mov dst, src
		}
	}
}

// ---- instruction selection ----

func (fg *funcGen) emitInst(inst ir.Inst) {
	a := fg.pg.asm
	switch i := inst.(type) {
	case *ir.Bin:
		fg.emitBin(i)
	case *ir.Un:
		fg.emitUn(i)
	case *ir.Cmp:
		fg.emitCmp(i)
	case *ir.Cast:
		fg.emitCast(i)
	case *ir.Mov:
		if i.Ty.IsFloat() {
			s := fg.useIntoF(i.Src, fA)
			d := fg.defIntoF(i.Dst, fA)
			a.emit(encFmovD(d, s))
		} else {
			s := fg.useInto(i.Src, rA)
			d := fg.defInto(i.Dst, rA)
			a.emit(encAddImm(true, d, s, 0)) // mov d, s
		}
	case *ir.SlotAddr:
		d := fg.defInto(i.Dst, rA)
		fg.addSP(d, fg.frame.slot(i.Slot)+int(i.Off))
	case *ir.GlobalAddr:
		d := fg.defInto(i.Dst, rA)
		a.LeaData(d, int64(fg.pg.globalOff[i.Global])+int64(i.Off))
	case *ir.StrAddr:
		d := fg.defInto(i.Dst, rA)
		a.LeaCStr(d, int64(fg.pg.strOff[i.Str]))
	case *ir.FuncAddr:
		d := fg.defInto(i.Dst, rA)
		fg.leaFunc(d, i.Func)
	case *ir.PtrAdd:
		base := fg.useInto(i.Base, rA)
		idx := fg.useInto(i.Index, rB)
		d := fg.defInto(i.Dst, rA)
		a.MovImm(rC, uint64(i.Stride))
		a.emit(encMul(true, rC, idx, rC)) // rC = index * stride
		a.emit(encAddReg(true, d, base, rC))
	case *ir.Load:
		fg.emitLoad(i)
	case *ir.Store:
		fg.emitStore(i)
	case *ir.MemCpy:
		fg.emitMemCpy(i)
	case *ir.MemZero:
		fg.emitMemZero(i)
	case *ir.Call:
		fg.emitCall(i)
	case *ir.PrimInst:
		fg.emitPrim(i)
	case *ir.TryBegin:
		fg.emitTryBegin(i)
	case *ir.TryEnd:
		fg.emitTryEnd()
	default:
		fg.fail("unsupported instruction %T", inst)
	}
	fg.endInst()
}

// emitTryBegin pushes block i.Pad's address onto the frame's landing-pad stack.
func (fg *funcGen) emitTryBegin(i *ir.TryBegin) {
	a := fg.pg.asm
	at := a.emit(encAdr(rA)) // rA = &Pad (patched locally)
	fg.fixups = append(fg.fixups, branchFixup{at: at, target: i.Pad, kind: fixAdr21})
	fg.loadSlot(rB, fg.frame.tryCountOff) // rB = count
	fg.addSP(rC, fg.frame.tryArrayOff)
	a.emit(encAddRegLsl(rC, rC, rB, 3)) // rC = &padArray[count]
	a.emit(encStr64(rA, rC, 0))
	a.emit(encAddImm(true, rB, rB, 1)) // count++
	fg.storeSlot(rB, fg.frame.tryCountOff)
}

// emitTryEnd pops the innermost landing pad on normal completion of a try.
func (fg *funcGen) emitTryEnd() {
	a := fg.pg.asm
	fg.loadSlot(rA, fg.frame.tryCountOff)
	a.emit(encSubImm(true, rA, rA, 1))
	fg.storeSlot(rA, fg.frame.tryCountOff)
}

// emitThrow raises an in-flight throw: set the throw flag, then run the dispatcher
// (the thrown value and Fs flags were written by the preceding stores).
func (fg *funcGen) emitThrow() {
	a := fg.pg.asm
	a.MovImm(rA, 1)
	a.LeaData(rB, int64(fg.pg.throwFlagOff))
	a.emit(encStr64(rA, rB, 0))
	at := a.emit(encB())
	fg.fixups = append(fg.fixups, branchFixup{at: at, target: dispatchTarget, kind: fixB26})
}

func (fg *funcGen) emitBin(i *ir.Bin) {
	a := fg.pg.asm
	if i.Ty.IsFloat() {
		fg.emitBinFloat(i)
		return
	}
	sf := is64(i.Ty)
	l := fg.useInto(i.Lhs, rA)
	r := fg.useInto(i.Rhs, rB)
	d := fg.defInto(i.Dst, rA)
	switch i.Op {
	case ir.BinAdd:
		a.emit(encAddReg(sf, d, l, r))
	case ir.BinSub:
		a.emit(encSubReg(sf, d, l, r))
	case ir.BinMul:
		a.emit(encMul(sf, d, l, r))
	case ir.BinDiv:
		if i.Signed {
			a.emit(encSdiv(sf, d, l, r))
		} else {
			a.emit(encUdiv(sf, d, l, r))
		}
	case ir.BinMod:
		if i.Signed {
			a.emit(encSdiv(sf, rC, l, r))
		} else {
			a.emit(encUdiv(sf, rC, l, r))
		}
		a.emit(encMsub(sf, d, rC, r, l)) // d = l - (l/r)*r
	case ir.BinBitAnd:
		a.emit(encAndReg(sf, d, l, r))
	case ir.BinBitOr:
		a.emit(encOrrReg(sf, d, l, r))
	case ir.BinBitXor:
		a.emit(encEorReg(sf, d, l, r))
	case ir.BinShl:
		a.emit(encLslv(sf, d, l, r))
	case ir.BinShr:
		if i.Signed {
			a.emit(encAsrv(sf, d, l, r))
		} else {
			a.emit(encLsrv(sf, d, l, r))
		}
	default:
		fg.fail("unsupported binary op %d", i.Op)
		return
	}
	fg.normalizeInto(d, d, i.Ty)
}

// emitBinFloat handles double-precision arithmetic.
func (fg *funcGen) emitBinFloat(i *ir.Bin) {
	a := fg.pg.asm
	if i.Op == ir.BinPow {
		// HolyC `\`` exponentiation -> libm pow(base, exp). Route operands through
		// their slots so the two argument moves can't clobber each other.
		fg.spillArgSources(i.Lhs, i.Rhs)
		fg.loadValF(i.Lhs, Reg(0))
		fg.loadValF(i.Rhs, Reg(1))
		a.CallImport(fg.pg.importIndex("_pow"))
		fg.writeFromF(i.Dst, Reg(0))
		return
	}
	l := fg.useIntoF(i.Lhs, fA)
	r := fg.useIntoF(i.Rhs, fB)
	d := fg.defIntoF(i.Dst, fA)
	switch i.Op {
	case ir.BinAdd:
		a.emit(encFadd(d, l, r))
	case ir.BinSub:
		a.emit(encFsub(d, l, r))
	case ir.BinMul:
		a.emit(encFmul(d, l, r))
	case ir.BinDiv:
		a.emit(encFdiv(d, l, r))
	default:
		fg.fail("unsupported float binary op %d", i.Op)
		return
	}
}

func (fg *funcGen) emitUn(i *ir.Un) {
	a := fg.pg.asm
	if i.Ty.IsFloat() {
		if i.Op != ir.UnNeg {
			fg.fail("unsupported float unary op %d", i.Op)
			return
		}
		s := fg.useIntoF(i.Src, fA)
		d := fg.defIntoF(i.Dst, fA)
		a.emit(encFneg(d, s))
		return
	}
	sf := is64(i.Ty)
	s := fg.useInto(i.Src, rA)
	d := fg.defInto(i.Dst, rA)
	switch i.Op {
	case ir.UnNeg:
		a.emit(encSubReg(sf, d, XZR, s))
	case ir.UnBitNot:
		a.emit(encOrnReg(sf, d, XZR, s))
	case ir.UnPopcount:
		// 64-bit population count: move to a vector reg, count bits per byte lane,
		// then sum the lanes (fA = d16 is reserved scratch, never pooled).
		a.emit(encFmovToD(fA, s))
		a.emit(encCnt8b(fA, fA))
		a.emit(encAddvB(fA, fA))
		a.emit(encFmovToX(d, fA))
	default:
		fg.fail("unsupported unary op %d", i.Op)
		return
	}
	fg.normalizeInto(d, d, i.Ty)
}

func (fg *funcGen) emitCmp(i *ir.Cmp) {
	a := fg.pg.asm
	if i.Ty.IsFloat() {
		l := fg.useIntoF(i.Lhs, fA)
		r := fg.useIntoF(i.Rhs, fB)
		d := fg.defInto(i.Dst, rA)
		a.emit(encFcmp(l, r))
		a.emit(encCset(true, d, fcmpCond(i.Op)))
		return
	}
	sf := is64(i.Ty)
	l := fg.useInto(i.Lhs, rA)
	r := fg.useInto(i.Rhs, rB)
	d := fg.defInto(i.Dst, rA)
	a.emit(encSubsReg(sf, XZR, l, r))
	a.emit(encCset(true, d, cmpCond(i.Op, i.Signed)))
}

// fcmpCond maps a comparison to the AArch64 condition for ordered FCMP results.
func fcmpCond(op ir.CmpOp) uint32 {
	switch op {
	case ir.CmpEq:
		return condEQ
	case ir.CmpNe:
		return condNE
	case ir.CmpLt:
		return condMI
	case ir.CmpLe:
		return condLS
	case ir.CmpGt:
		return condGT
	case ir.CmpGe:
		return condGE
	}
	return condEQ
}

func cmpCond(op ir.CmpOp, signed bool) uint32 {
	switch op {
	case ir.CmpEq:
		return condEQ
	case ir.CmpNe:
		return condNE
	case ir.CmpLt:
		if signed {
			return condLT
		}
		return condLO
	case ir.CmpLe:
		if signed {
			return condLE
		}
		return condLS
	case ir.CmpGt:
		if signed {
			return condGT
		}
		return condHI
	case ir.CmpGe:
		if signed {
			return condGE
		}
		return condHS
	}
	return condEQ
}

func (fg *funcGen) emitCast(i *ir.Cast) {
	a := fg.pg.asm
	switch {
	case i.From.IsFloat() && i.To.IsFloat():
		// double -> double: a no-op bit copy.
		s := fg.useIntoF(i.Src, fA)
		d := fg.defIntoF(i.Dst, fA)
		a.emit(encFmovD(d, s))
	case !i.From.IsFloat() && i.To.IsFloat():
		// integer -> double.
		s := fg.useInto(i.Src, rA)
		d := fg.defIntoF(i.Dst, fA)
		if i.From.IsSigned() {
			a.emit(encScvtf(d, s))
		} else {
			a.emit(encUcvtf(d, s))
		}
	case i.From.IsFloat() && !i.To.IsFloat():
		// double -> integer (toward zero), then present at To's width.
		s := fg.useIntoF(i.Src, fA)
		d := fg.defInto(i.Dst, rA)
		if i.To.IsSigned() {
			a.emit(encFcvtzs(d, s))
		} else {
			a.emit(encFcvtzu(d, s))
		}
		fg.normalizeInto(d, d, i.To)
	default:
		// Integer cast: re-present the source (canonical for From) at To's width.
		s := fg.useInto(i.Src, rA)
		d := fg.defInto(i.Dst, rB)
		fg.normalizeInto(d, s, i.To)
	}
}

func (fg *funcGen) emitLoad(i *ir.Load) {
	addr := fg.useInto(i.Addr, rA)
	if i.Ty.IsFloat() {
		// A float load must land in a double register, not an integer one.
		d := fg.defIntoF(i.Dst, fA)
		fg.pg.asm.emit(encLdrD(d, addr, 0))
		return
	}
	d := fg.defInto(i.Dst, rB)
	fg.loadWidth(d, addr, i.Ty)
}

func (fg *funcGen) emitStore(i *ir.Store) {
	addr := fg.useInto(i.Addr, rA)
	val := fg.useInto(i.Val, rB)
	fg.storeWidth(val, addr, i.Ty)
}

func (fg *funcGen) emitMemCpy(i *ir.MemCpy) {
	a := fg.pg.asm
	dst := fg.useInto(i.Dst, rA)
	src := fg.useInto(i.Src, rB)
	off := uint32(0)
	rem := i.Len
	for rem >= 8 {
		a.emit(encLdr64(rC, src, off/8))
		a.emit(encStr64(rC, dst, off/8))
		off += 8
		rem -= 8
	}
	for rem > 0 {
		a.emit(encLdrb(rC, src, off))
		a.emit(encStrb(rC, dst, off))
		off++
		rem--
	}
}

func (fg *funcGen) emitMemZero(i *ir.MemZero) {
	a := fg.pg.asm
	dst := fg.useInto(i.Dst, rA)
	off := uint32(0)
	rem := i.Len
	for rem >= 8 {
		a.emit(encStr64(XZR, dst, off/8))
		off += 8
		rem -= 8
	}
	for rem > 0 {
		a.emit(encStrb(XZR, dst, off))
		off++
		rem--
	}
}

// ---- calls ----

func (fg *funcGen) emitCall(c *ir.Call) {
	a := fg.pg.asm
	tys := make([]ir.ArgTy, len(c.Args))
	for k, arg := range c.Args {
		tys[k] = arg.Ty
	}
	// A by-value aggregate return passes its hidden $sret pointer in x0, so the
	// real arguments start at x1.
	startInt := 0
	if c.Sret != nil {
		startInt = 1
	}
	locs, _ := classifyArgsFrom(tys, startInt)

	// Route every argument (and the indirect callee / sret pointer) through its
	// home slot so the moves into the ABI registers can't clobber one another.
	for _, arg := range c.Args {
		fg.spillArgSources(arg.Val)
	}
	if c.Sret != nil {
		fg.spillArgSources(*c.Sret)
	}
	if c.Callee.Kind == ir.CalleeIndirect {
		fg.spillArgSources(c.Callee.Val)
	}

	// Stack arguments first (they use IP0 as scratch), then register arguments.
	// Stack args are passed as raw 8-byte bit copies regardless of class.
	for k, arg := range c.Args {
		if locs[k].inReg {
			continue
		}
		fg.loadVal(arg.Val, IP0)
		a.emit(encStr64(IP0, SP, uint32(locs[k].stackOff/8)))
	}
	for k, arg := range c.Args {
		if !locs[k].inReg {
			continue
		}
		if locs[k].isFloat {
			fg.loadValF(arg.Val, locs[k].reg) // reg is the fp index -> d register
		} else {
			fg.loadVal(arg.Val, locs[k].reg)
		}
	}
	if c.Sret != nil {
		fg.loadVal(*c.Sret, X0) // hidden leading $sret pointer
	}

	switch c.Callee.Kind {
	case ir.CalleeDirect:
		at := a.emit(encBl())
		fg.pg.textRelocs = append(fg.pg.textRelocs, textReloc{at: at, kind: macho.RelocARM64Branch26, name: c.Callee.Name})
	case ir.CalleeIndirect:
		fg.loadVal(c.Callee.Val, IP0) // reads the spilled slot
		a.emit(encBlr(IP0))
	}

	if c.Dst != nil {
		if c.Ret.Kind == ir.RetScalar && c.Ret.Ty.IsFloat() {
			fg.writeFromF(*c.Dst, Reg(0)) // d0
		} else {
			fg.writeFrom(*c.Dst, X0)
		}
	}

	// A HolyC call may have thrown; if so, divert to the dispatcher, which either
	// transfers to a local landing pad or returns to propagate the throw.
	if fg.pg.usesExc {
		fg.loadResultThenCheckThrow()
	}
}

// loadResultThenCheckThrow tests the global throw flag after a call and branches
// to the exception dispatcher when an unwind is in flight.
func (fg *funcGen) loadResultThenCheckThrow() {
	a := fg.pg.asm
	a.LeaData(IP0, int64(fg.pg.throwFlagOff))
	a.emit(encLdr64(IP1, IP0, 0))
	at := a.emit(encCbnz(true, IP1))
	fg.fixups = append(fg.fixups, branchFixup{at: at, target: dispatchTarget, kind: fixCond19})
}

// callFunc emits a direct call (bl) to a function resolved by name.
func (fg *funcGen) callFunc(name string) {
	at := fg.pg.asm.emit(encBl())
	fg.pg.textRelocs = append(fg.pg.textRelocs, textReloc{at: at, kind: macho.RelocARM64Branch26, name: name})
}

func (fg *funcGen) leaFunc(rd Reg, name string) {
	a := fg.pg.asm
	at := a.emit(encAdrp(rd))
	fg.pg.textRelocs = append(fg.pg.textRelocs, textReloc{at: at, kind: macho.RelocARM64Page21, name: name})
	at = a.emit(encAddImm(true, rd, rd, 0))
	fg.pg.textRelocs = append(fg.pg.textRelocs, textReloc{at: at, kind: macho.RelocARM64PageOff12, name: name})
}

// ---- terminators ----

func (fg *funcGen) emitTerm(term ir.Term) {
	a := fg.pg.asm
	switch t := term.(type) {
	case *ir.Br:
		fg.branchTo(t.Target)
	case *ir.CondBr:
		fg.emitCondBr(t)
	case *ir.Switch:
		fg.emitSwitch(t)
	case *ir.RetTerm:
		if t.Val != nil {
			if fg.f.Ret.Kind == ir.RetScalar && fg.f.Ret.Ty.IsFloat() {
				fg.readIntoF(*t.Val, Reg(0)) // d0
			} else {
				fg.readInto(*t.Val, X0)
			}
		}
		fg.emitEpilogue()
	case *ir.Throw, *ir.Rethrow:
		fg.emitThrow()
	case *ir.Unreachable:
		// Nothing reaches here; emit a trap to be safe.
		a.emit(0xd4200000) // brk #0
	default:
		fg.fail("unsupported terminator %T", term)
	}
}

// branchTo emits a branch to target, omitting it if target is the next block.
func (fg *funcGen) branchTo(target ir.BlockId) {
	a := fg.pg.asm
	if fg.isNext(target) {
		return
	}
	at := a.emit(encB())
	fg.fixups = append(fg.fixups, branchFixup{at: at, target: target, kind: fixB26})
}

// isNext reports whether target immediately follows the current block in layout,
// so an explicit branch can be elided in favor of fall-through.
func (fg *funcGen) isNext(target ir.BlockId) bool {
	pos := fg.orderPos[fg.curBlock]
	return pos+1 < len(fg.order) && fg.order[pos+1] == target
}

func (fg *funcGen) emitCondBr(t *ir.CondBr) {
	a := fg.pg.asm
	switch t.Cond.Kind {
	case ir.CondNonZero:
		sf := is64(t.Cond.Ty)
		v := fg.useInto(t.Cond.Val, rA)
		at := a.emit(encCbnz(sf, v))
		fg.fixups = append(fg.fixups, branchFixup{at: at, target: t.T, kind: fixCond19})
	case ir.CondCmp:
		if t.Cond.Ty.IsFloat() {
			l := fg.useIntoF(t.Cond.Lhs, fA)
			r := fg.useIntoF(t.Cond.Rhs, fB)
			a.emit(encFcmp(l, r))
			at := a.emit(encBcond(fcmpCond(t.Cond.Op)))
			fg.fixups = append(fg.fixups, branchFixup{at: at, target: t.T, kind: fixCond19})
		} else {
			sf := is64(t.Cond.Ty)
			l := fg.useInto(t.Cond.Lhs, rA)
			r := fg.useInto(t.Cond.Rhs, rB)
			a.emit(encSubsReg(sf, XZR, l, r))
			at := a.emit(encBcond(cmpCond(t.Cond.Op, t.Cond.Signed)))
			fg.fixups = append(fg.fixups, branchFixup{at: at, target: t.T, kind: fixCond19})
		}
	}
	fg.branchTo(t.F)
}

func (fg *funcGen) emitSwitch(t *ir.Switch) {
	a := fg.pg.asm
	sf := is64(t.Ty)
	val := fg.useInto(t.Val, rA)
	for _, c := range t.Cases {
		// (val - Lo) as unsigned <= (Hi - Lo)  ->  in range.
		a.MovImm(rB, uint64(c.Lo))
		a.emit(encSubReg(sf, rC, val, rB))
		a.MovImm(rB, uint64(c.Hi-c.Lo))
		a.emit(encSubsReg(sf, XZR, rC, rB))
		at := a.emit(encBcond(condLS))
		fg.fixups = append(fg.fixups, branchFixup{at: at, target: c.Block, kind: fixCond19})
	}
	fg.branchTo(t.Default)
}

func (fg *funcGen) patchBranches() {
	a := fg.pg.asm
	for _, fx := range fg.fixups {
		target, ok := fg.blockStart[fx.target]
		if !ok {
			fg.fail("branch to unknown block %d", fx.target)
			return
		}
		disp := target - fx.at
		word := a.wordAt(fx.at)
		switch fx.kind {
		case fixB26:
			word = setImm26(word, int32(disp/4))
		case fixCond19:
			word = setImm19(word, int32(disp/4))
		case fixAdr21:
			word = setAdrImm(word, int32(disp))
		}
		a.setWordAt(fx.at, word)
	}
}

// setAdrImm writes a signed 21-bit byte offset into an ADR word (immlo at bits
// 30:29, immhi at 23:5).
func setAdrImm(word uint32, byteDelta int32) uint32 {
	v := uint32(byteDelta) & 0x1fffff
	immlo := v & 0x3
	immhi := (v >> 2) & 0x7ffff
	word &^= (0x3 << 29) | (0x7ffff << 5)
	return word | (immlo << 29) | (immhi << 5)
}
