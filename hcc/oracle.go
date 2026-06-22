package hcc

// The conformance oracle: a tree-of-blocks interpreter for the SSA IR. It runs the
// optimized ir.Program produced by Lower (the output of lower.go) — the optimizer
// pipeline preserves observable behavior, and every native backend consumes that
// same IR and matches this interpreter byte-for-byte. It executes a program via
// RunProgram (the synthesised @entry) or Run (a named function). It covers the whole
// implemented language: scalar and aggregate computation, control flow (incl. switch),
// direct/indirect calls and aggregate-by-value (sret), the pure-HolyC printf path
// (varargs, lowered to ordinary calls bottoming at StdWrite), globals, string literals,
// exceptions (try/throw over Fs), and the full impure-primitive set (clock, fd/file I/O,
// sockets, fs mutation, process ids, threads run synchronously at spawn, atomics, futex)
// plus real argv/env/stdin and Exit.
//
// Memory is three disjoint regions in one flat address space (the "what GCC does"
// model: pointers are real addresses): a per-call stack (bump-allocated, reclaimed on
// return), a read-mostly data region for string literals and globals, and a heap for
// MAlloc. Functions occupy a fourth synthetic range so &Func and indirect calls work.
// Arithmetic, comparison, and casts read the signedness/width that lowering already
// froze into the IR ops, via the shared ir.EvalBin/ir.EvalCmp (and castTo), so the
// interpreter and the backends (and the constant folder) can't re-derive them differently.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"math/bits"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/adam-soph/solomon/hcc/ast"
	"github.com/adam-soph/solomon/hcc/ir"
)

// Region bases for the flat address space.
const (
	dataBase uint64 = 0x1000_0000 // string literals and globals
	heapBase uint64 = 0x4000_0000 // MAlloc
	funcBase uint64 = 0x8000_0000 // &Func yields funcBase+index; an indirect call maps it back
)

// oracleStart anchors the monotonic clock (NanoNS), captured once at startup.
var oracleStart = time.Now()

// Unwinding sentinels. Exit / ThreadExit set a field on the memory and return one of
// these; the run entry points treat any error as a clean finish when that field is set.
var (
	errExit       = errors.New("program called Exit")
	errThreadExit = errors.New("thread called ThreadExit")
)

// truthy reports whether a runtime value is non-zero (the branch test for NonZero).
func truthy(v ir.RVal) bool {
	if v.IsFloat() {
		return v.AsF64() != 0
	}
	return v.AsI64() != 0
}

// ---- memory ----

// fdKind tags an interpreter file descriptor.
type fdKind int

const (
	fdPendingSocket fdKind = iota // a reserved-but-unconnected socket
	fdTCP                         // a live TCP stream
	fdFile                        // an open file
)

// fdObj is an open descriptor: a pending socket, a TCP connection, or a file. Read/Write
// go to the stream or file; LSeek works only on a file.
type fdObj struct {
	kind fdKind
	file *os.File
	conn net.Conn
}

// regKey identifies a modeled Windows registry value by (key path, value name).
type regKey struct{ path, name string }

// regVal is a stored registry value: its raw bytes and REG_* type.
type regVal struct {
	bytes []byte
	ty    uint32
}

// mem is a flat byte-addressable memory in three disjoint regions (stack/data/heap),
// each a []byte indexed by an address minus its region base. The stack starts past a
// 16-byte reserved hole so address 0 is null. out accumulates StdWrite to fd 1.
type mem struct {
	stack     []byte
	data      []byte
	heap      []byte
	heapSizes map[uint64]uint64
	out       []byte

	// Open file descriptors for the POSIX fd primitives, plus the next synthetic fd
	// past stdin/out/err.
	fds    map[int64]*fdObj
	nextFd int64

	// Thread/Join run synchronously: the body runs at spawn and its return is stashed
	// here for Join.
	threadResults map[int64]int64
	nextThread    int64

	// The program's standard input (fd 0).
	input io.Reader

	// Set by Exit(code): unwinds the run and finishes with the output so far.
	exit *int64
	// Set by ThreadExit(ret): unwinds to the nearest Thread spawn, which takes it as
	// the thread's join value. On the main flow it is treated like Exit.
	threadExit *int64

	// The last Win32 error, for GetLastError.
	lastError uint32
	// In-memory Windows registry for the Reg* WinCalls: reg_open maps an open HKEY
	// handle to its key path (seeded with the predefined roots); reg_values maps
	// (key path, value name) to (bytes, type).
	regOpen   map[int64]string
	regValues map[regKey]regVal
	nextHkey  int64
}

func newMem(data []byte, input io.Reader) *mem {
	return &mem{
		stack:         make([]byte, 16),
		data:          data,
		heapSizes:     map[uint64]uint64{},
		fds:           map[int64]*fdObj{},
		nextFd:        3,
		threadResults: map[int64]int64{},
		nextThread:    1,
		input:         input,
		regOpen: map[int64]string{
			-2147483648: "HKCR", // HKEY_CLASSES_ROOT
			-2147483647: "HKCU", // HKEY_CURRENT_USER
			-2147483646: "HKLM", // HKEY_LOCAL_MACHINE
		},
		regValues: map[regKey]regVal{},
		nextHkey:  0x10000,
	}
}

// regionFor returns the backing slice (by pointer, so writes can grow it) and the
// in-region offset for addr.
func (m *mem) regionFor(addr uint64) (*[]byte, uint64) {
	if addr >= heapBase {
		return &m.heap, addr - heapBase
	}
	if addr >= dataBase {
		return &m.data, addr - dataBase
	}
	return &m.stack, addr
}

// readCstr reads a NUL-terminated C string from addr.
func (m *mem) readCstr(addr uint64) []byte {
	sp, off := m.regionFor(addr)
	s := *sp
	var out []byte
	for i := int(off); i < len(s); i++ {
		if s[i] == 0 {
			break
		}
		out = append(out, s[i])
	}
	return out
}

func (m *mem) readBytes(addr uint64, n int) []byte {
	sp, off := m.regionFor(addr)
	s := *sp
	out := make([]byte, n)
	for k := 0; k < n; k++ {
		idx := int(off) + k
		if idx >= 0 && idx < len(s) {
			out[k] = s[idx]
		}
	}
	return out
}

func (m *mem) writeBytes(addr uint64, b []byte) {
	sp, off := m.regionFor(addr)
	end := int(off) + len(b)
	if len(*sp) < end {
		*sp = append(*sp, make([]byte, end-len(*sp))...)
	}
	copy((*sp)[int(off):end], b)
}

func (m *mem) load(addr uint64, ty ir.Ty) ir.RVal {
	b := m.readBytes(addr, int(ty.Size()))
	var raw [8]byte
	copy(raw[:], b)
	u := binary.LittleEndian.Uint64(raw[:])
	switch ty {
	case ir.TyF64:
		return ir.FloatRVal(math.Float64frombits(u))
	case ir.TyI8:
		return ir.IntRVal(int64(int8(uint8(u))))
	case ir.TyU8:
		return ir.IntRVal(int64(uint8(u)))
	case ir.TyI16:
		return ir.IntRVal(int64(int16(uint16(u))))
	case ir.TyU16:
		return ir.IntRVal(int64(uint16(u)))
	case ir.TyI32:
		return ir.IntRVal(int64(int32(uint32(u))))
	case ir.TyU32:
		return ir.IntRVal(int64(uint32(u)))
	default: // I64, U64, Ptr
		return ir.IntRVal(int64(u))
	}
}

func (m *mem) store(addr uint64, ty ir.Ty, v ir.RVal) {
	n := int(ty.Size())
	var b uint64
	if ty == ir.TyF64 {
		b = math.Float64bits(v.AsF64())
	} else {
		b = uint64(v.AsI64())
	}
	var raw [8]byte
	binary.LittleEndian.PutUint64(raw[:], b)
	m.writeBytes(addr, raw[:n])
}

func (m *mem) memcpy(dst, src uint64, length uint32) {
	tmp := m.readBytes(src, int(length))
	m.writeBytes(dst, tmp)
}

func (m *mem) memzero(dst uint64, length uint32) {
	m.writeBytes(dst, make([]byte, int(length)))
}

func (m *mem) allocStack(size, align uint32) uint64 {
	a := int(align)
	if a < 1 {
		a = 1
	}
	aligned := ((len(m.stack) + a - 1) / a) * a
	sz := int(size)
	if sz < 1 {
		sz = 1
	}
	end := aligned + sz
	if len(m.stack) < end {
		m.stack = append(m.stack, make([]byte, end-len(m.stack))...)
	}
	return uint64(aligned)
}

func (m *mem) allocHeap(size int64) uint64 {
	if size < 0 {
		size = 0
	}
	aligned := ((len(m.heap) + 15) / 16) * 16
	alloc := int(size)
	if alloc < 1 {
		alloc = 1
	}
	end := aligned + alloc
	if len(m.heap) < end {
		m.heap = append(m.heap, make([]byte, end-len(m.heap))...)
	}
	addr := heapBase + uint64(aligned)
	m.heapSizes[addr] = uint64(size)
	return addr
}

// ---- outcomes ----

// outcome is how a function invocation finished: a normal return (with an optional
// value) or an uncaught exception unwinding to a caller's try.
type outcome struct {
	threw  bool
	hasVal bool
	val    ir.RVal
}

// ---- the oracle ----

// Oracle is an IR interpreter over one program. It holds the static data image (string
// literals and globals) laid out once; each run seeds a fresh mem from it.
type Oracle struct {
	prog       *ir.Program
	funcs      map[string]*ir.Func
	funcList   []*ir.Func // functions by synthetic address index (funcBase + i)
	funcIndex  map[string]int
	data       []byte
	strAddr    []uint64
	globalAddr []uint64
	// args is the command line exposed via argc/argv (args[0] is the program name).
	args []string
	// input is the program's standard input (fd 0), consumed on the next run.
	input io.Reader
}

// NewOracle lays out the static data region (string literals first, then globals,
// each at a stable address; globals are zero-filled, their initializers run in @entry)
// and indexes the functions.
func NewOracle(prog *ir.Program) *Oracle {
	var data []byte
	strAddr := make([]uint64, 0, len(prog.Strings))
	for _, s := range prog.Strings {
		strAddr = append(strAddr, dataBase+uint64(len(data)))
		data = append(data, s...)
	}
	globalAddr := make([]uint64, 0, len(prog.Globals))
	for i := range prog.Globals {
		g := &prog.Globals[i]
		align := int(g.Align)
		if align < 1 {
			align = 1
		}
		for len(data)%align != 0 {
			data = append(data, 0)
		}
		globalAddr = append(globalAddr, dataBase+uint64(len(data)))
		sz := int(g.Size)
		if sz < 1 {
			sz = 1
		}
		data = append(data, make([]byte, sz)...)
	}
	funcs := make(map[string]*ir.Func, len(prog.Funcs))
	funcList := make([]*ir.Func, 0, len(prog.Funcs))
	funcIndex := make(map[string]int, len(prog.Funcs))
	for i := range prog.Funcs {
		f := &prog.Funcs[i]
		funcs[f.Name] = f
		funcIndex[f.Name] = len(funcList)
		funcList = append(funcList, f)
	}
	return &Oracle{
		prog:       prog,
		funcs:      funcs,
		funcList:   funcList,
		funcIndex:  funcIndex,
		data:       data,
		strAddr:    strAddr,
		globalAddr: globalAddr,
		args:       []string{"hcc"},
	}
}

// SetArgs sets the command line visible through argc/argv (args[0] = program name).
func (o *Oracle) SetArgs(args []string) {
	if len(args) > 0 {
		o.args = args
	}
}

// SetInput sets the program's standard input (fd 0), consumed by the next run.
func (o *Oracle) SetInput(r io.Reader) { o.input = r }

// funcAt resolves a function-pointer address to its function.
func (o *Oracle) funcAt(addr uint64) *ir.Func {
	if addr < funcBase {
		return nil
	}
	idx := int(addr - funcBase)
	if idx < 0 || idx >= len(o.funcList) {
		return nil
	}
	return o.funcList[idx]
}

// freshMem builds a memory image with Fs seeded to a zeroed KTask region and the
// command line / environment seeded.
func (o *Oracle) freshMem() *mem {
	in := o.input
	o.input = nil
	if in == nil {
		in = bytes.NewReader(nil)
	}
	m := newMem(append([]byte(nil), o.data...), in)
	for i := range o.prog.Globals {
		if o.prog.Globals[i].Name == "Fs" {
			var size uint64 = 8
			if o.prog.Layouts != nil {
				if s := o.prog.Layouts.SizeOf(&ast.NamedType{Name: "KTask"}); s > size {
					size = s
				}
			}
			task := m.allocHeap(int64(size))
			m.store(o.globalAddr[i], ir.TyPtr, ir.IntRVal(int64(task)))
			break
		}
	}
	o.seedCommandLine(m)
	return m
}

// seedCommandLine seeds argc/argv/envp (when the program registered them) to the
// configured command line and the real process environment, matching the backends.
func (o *Oracle) seedCommandLine(m *mem) {
	storeGlobal := func(name string, v int64) bool {
		for i := range o.prog.Globals {
			if o.prog.Globals[i].Name == name {
				m.store(o.globalAddr[i], ir.TyPtr, ir.IntRVal(v))
				return true
			}
		}
		return false
	}
	// Build a NULL-terminated char*[] of NUL-terminated strings; return its base.
	makeArgv := func(items [][]byte) uint64 {
		base := m.allocHeap(int64((len(items) + 1) * 8))
		for i, s := range items {
			p := m.allocHeap(int64(len(s) + 1))
			m.writeBytes(p, s)
			m.writeBytes(p+uint64(len(s)), []byte{0})
			m.store(base+uint64(i*8), ir.TyPtr, ir.IntRVal(int64(p)))
		}
		m.store(base+uint64(len(items)*8), ir.TyPtr, ir.IntRVal(0))
		return base
	}
	if storeGlobal("argc", int64(len(o.args))) {
		argv := make([][]byte, len(o.args))
		for i, a := range o.args {
			argv[i] = []byte(a)
		}
		storeGlobal("argv", int64(makeArgv(argv)))
	}
	hasEnvp := false
	for i := range o.prog.Globals {
		if o.prog.Globals[i].Name == "envp" {
			hasEnvp = true
			break
		}
	}
	if hasEnvp {
		env := os.Environ()
		items := make([][]byte, len(env))
		for i, e := range env {
			items[i] = []byte(e)
		}
		storeGlobal("envp", int64(makeArgv(items)))
	}
}

// Run executes function name with args, returning its result. The bool is false for a
// void return or an uncaught throw (or Exit/ThreadExit).
func (o *Oracle) Run(name string, args []ir.RVal) (ir.RVal, bool, error) {
	f, ok := o.funcs[name]
	if !ok {
		return ir.RVal{}, false, fmt.Errorf("no such function: %s", name)
	}
	m := o.freshMem()
	out, err := o.execFunc(f, args, m)
	if err != nil {
		if m.exit != nil || m.threadExit != nil {
			return ir.RVal{}, false, nil
		}
		return ir.RVal{}, false, err
	}
	if out.threw {
		return ir.RVal{}, false, nil
	}
	if out.hasVal {
		return out.val, true, nil
	}
	return ir.RVal{}, false, nil
}

// RunProgram runs the synthesised top-level @entry and returns the raw StdWrite-to-fd-1
// output bytes (the program's real stdout, byte-exact). An uncaught throw — or Exit —
// finishes cleanly after the output so far.
func (o *Oracle) RunProgram() ([]byte, error) {
	m := o.freshMem()
	if f, ok := o.funcs[ir.ENTRY]; ok {
		_, err := o.execFunc(f, nil, m)
		if err != nil && m.exit == nil && m.threadExit == nil {
			return nil, err
		}
	}
	return m.out, nil
}

func (o *Oracle) execFunc(f *ir.Func, args []ir.RVal, m *mem) (outcome, error) {
	frameStart := len(m.stack)
	slotBase := make([]uint64, len(f.Slots))
	for i := range f.Slots {
		slotBase[i] = m.allocStack(f.Slots[i].Size, f.Slots[i].Align)
	}
	regs := make([]ir.RVal, f.NVregs)
	for i := range f.Params {
		if i < len(args) {
			regs[f.Params[i].Vreg] = args[i]
		}
	}
	out, err := o.runBlocks(f, regs, slotBase, m)
	m.stack = m.stack[:frameStart] // reclaim the frame
	return out, err
}

func (o *Oracle) runBlocks(f *ir.Func, regs []ir.RVal, slotBase []uint64, m *mem) (outcome, error) {
	// Active try landing pads, innermost last (a per-frame exception stack).
	var tryStack []ir.BlockId
	cur := f.Entry
	var prev ir.BlockId
	havePrev := false

blocks:
	for {
		b := &f.Blocks[cur]

		if havePrev && len(b.Phis) > 0 {
			resolved := make([]ir.RVal, len(b.Phis))
			for i := range b.Phis {
				resolved[i] = o.evalPhi(b.Phis[i], prev, regs)
			}
			for i := range b.Phis {
				regs[b.Phis[i].Dst] = resolved[i]
			}
		}

		for _, inst := range b.Insts {
			switch in := inst.(type) {
			case *ir.TryBegin:
				tryStack = append(tryStack, in.Pad)
			case *ir.TryEnd:
				if n := len(tryStack); n > 0 {
					tryStack = tryStack[:n-1]
				}
			default:
				threw, err := o.execInst(inst, regs, slotBase, m)
				if err != nil {
					return outcome{}, err
				}
				if threw {
					if n := len(tryStack); n > 0 {
						pad := tryStack[n-1]
						tryStack = tryStack[:n-1]
						prev, havePrev, cur = cur, true, pad
						continue blocks
					}
					return outcome{threw: true}, nil
				}
			}
		}

		switch t := b.Term.(type) {
		case *ir.Br:
			prev, havePrev, cur = cur, true, t.Target
		case *ir.CondBr:
			take := o.evalCond(t.Cond, regs)
			prev, havePrev = cur, true
			if take {
				cur = t.T
			} else {
				cur = t.F
			}
		case *ir.Switch:
			v := o.rd(t.Val, regs).AsI64()
			target := t.Default
			for _, c := range t.Cases {
				if c.Lo <= v && v <= c.Hi {
					target = c.Block
					break
				}
			}
			prev, havePrev, cur = cur, true, target
		case *ir.RetTerm:
			if t.Val != nil {
				return outcome{hasVal: true, val: o.rd(*t.Val, regs)}, nil
			}
			return outcome{}, nil
		case *ir.Throw, *ir.Rethrow:
			// The throw value and Fs flags were written by the preceding stores;
			// here we only transfer control to the nearest handler, else unwind.
			if n := len(tryStack); n > 0 {
				pad := tryStack[n-1]
				tryStack = tryStack[:n-1]
				prev, havePrev, cur = cur, true, pad
			} else {
				return outcome{threw: true}, nil
			}
		case *ir.Unreachable:
			return outcome{}, errors.New("reached an unreachable block")
		default:
			return outcome{}, fmt.Errorf("unknown terminator: %T", b.Term)
		}
	}
}

func (o *Oracle) evalPhi(phi ir.Phi, prev ir.BlockId, regs []ir.RVal) ir.RVal {
	for _, pa := range phi.Args {
		if pa.Pred == prev {
			return o.rd(pa.Val, regs)
		}
	}
	return ir.IntRVal(0)
}

func (o *Oracle) rd(v ir.Val, regs []ir.RVal) ir.RVal {
	switch v.Kind {
	case ir.ValReg:
		return regs[v.Reg]
	case ir.ValImmInt:
		return ir.IntRVal(v.Int)
	default: // ValImmF64
		return ir.FloatRVal(math.Float64frombits(v.Bits))
	}
}

func (o *Oracle) evalCond(c ir.Cond, regs []ir.RVal) bool {
	switch c.Kind {
	case ir.CondNonZero:
		return truthy(o.rd(c.Val, regs))
	default: // CondCmp
		l := o.rd(c.Lhs, regs)
		r := o.rd(c.Rhs, regs)
		return ir.EvalCmp(c.Op, c.Ty, c.Signed, l, r)
	}
}

func (o *Oracle) execInst(inst ir.Inst, regs []ir.RVal, slotBase []uint64, m *mem) (bool, error) {
	switch in := inst.(type) {
	case *ir.Bin:
		v, err := ir.EvalBin(in.Op, in.Ty, in.Signed, o.rd(in.Lhs, regs), o.rd(in.Rhs, regs))
		if err != nil {
			return false, err
		}
		regs[in.Dst] = v
	case *ir.Un:
		v := o.rd(in.Src, regs)
		switch in.Op {
		case ir.UnNeg:
			if in.Ty.IsFloat() {
				regs[in.Dst] = ir.FloatRVal(-v.AsF64())
			} else {
				regs[in.Dst] = ir.IntRVal(-v.AsI64()) // Go negates MinInt64 to itself (wraps)
			}
		case ir.UnBitNot:
			regs[in.Dst] = ir.IntRVal(^v.AsI64())
		case ir.UnPopcount:
			regs[in.Dst] = ir.IntRVal(int64(bits.OnesCount64(uint64(v.AsI64()))))
		}
	case *ir.Cast:
		regs[in.Dst] = castTo(in.To, o.rd(in.Src, regs))
	case *ir.Mov:
		regs[in.Dst] = o.rd(in.Src, regs)
	case *ir.Cmp:
		if ir.EvalCmp(in.Op, in.Ty, in.Signed, o.rd(in.Lhs, regs), o.rd(in.Rhs, regs)) {
			regs[in.Dst] = ir.IntRVal(1)
		} else {
			regs[in.Dst] = ir.IntRVal(0)
		}
	case *ir.SlotAddr:
		regs[in.Dst] = ir.IntRVal(int64(slotBase[in.Slot]) + int64(in.Off))
	case *ir.StrAddr:
		regs[in.Dst] = ir.IntRVal(int64(o.strAddr[in.Str]))
	case *ir.GlobalAddr:
		regs[in.Dst] = ir.IntRVal(int64(o.globalAddr[in.Global]) + int64(in.Off))
	case *ir.FuncAddr:
		idx, ok := o.funcIndex[in.Func]
		if !ok {
			return false, fmt.Errorf("address of unknown function: %s", in.Func)
		}
		regs[in.Dst] = ir.IntRVal(int64(funcBase + uint64(idx)))
	case *ir.PtrAdd:
		base := o.rd(in.Base, regs).AsI64()
		idx := o.rd(in.Index, regs).AsI64()
		regs[in.Dst] = ir.IntRVal(base + idx*int64(in.Stride))
	case *ir.Load:
		regs[in.Dst] = m.load(uint64(o.rd(in.Addr, regs).AsI64()), in.Ty)
	case *ir.Store:
		m.store(uint64(o.rd(in.Addr, regs).AsI64()), in.Ty, o.rd(in.Val, regs))
	case *ir.MemCpy:
		m.memcpy(uint64(o.rd(in.Dst, regs).AsI64()), uint64(o.rd(in.Src, regs).AsI64()), in.Len)
	case *ir.MemZero:
		m.memzero(uint64(o.rd(in.Dst, regs).AsI64()), in.Len)
	case *ir.PrimInst:
		vals := make([]ir.RVal, len(in.Args))
		for i, a := range in.Args {
			vals[i] = o.rd(a, regs)
		}
		w := ir.TyI64
		if in.Width != nil {
			w = *in.Width
		}
		r, err := o.execPrim(in.Prim, vals, w, m)
		if err != nil {
			return false, err
		}
		if in.Dst != nil {
			regs[*in.Dst] = r
		}
	case *ir.Call:
		var f *ir.Func
		switch in.Callee.Kind {
		case ir.CalleeDirect:
			ff, ok := o.funcs[in.Callee.Name]
			if !ok {
				return false, fmt.Errorf("no such function: %s", in.Callee.Name)
			}
			f = ff
		default: // CalleeIndirect
			f = o.funcAt(uint64(o.rd(in.Callee.Val, regs).AsI64()))
			if f == nil {
				return false, errors.New("call through an invalid function pointer")
			}
		}
		// An aggregate return is delivered through the hidden leading $sret pointer.
		argvals := make([]ir.RVal, 0, len(in.Args)+1)
		if in.Sret != nil {
			argvals = append(argvals, o.rd(*in.Sret, regs))
		}
		for _, av := range in.Args {
			argvals = append(argvals, o.rd(av.Val, regs))
		}
		out, err := o.execFunc(f, argvals, m)
		if err != nil {
			return false, err
		}
		if out.threw {
			// The callee threw without catching: propagate to this frame's nearest try.
			return true, nil
		}
		if in.Dst != nil {
			if out.hasVal {
				regs[*in.Dst] = out.val
			} else {
				regs[*in.Dst] = ir.IntRVal(0)
			}
		}
	default:
		return false, fmt.Errorf("IR instruction not yet interpreted: %T", inst)
	}
	return false, nil
}

// castTo dispatches a type cast on the Cast.To field lowering froze in. The signed path
// reuses RVal.AsI64 (the shared folder semantics); float→unsigned goes via uint64 so
// the conversion wraps consistently (f → u64 → i64).
func castTo(to ir.Ty, v ir.RVal) ir.RVal {
	var i int64
	if v.IsFloat() && (to == ir.TyU8 || to == ir.TyU16 || to == ir.TyU32 || to == ir.TyU64) {
		i = int64(uint64(v.AsF64()))
	} else {
		i = v.AsI64()
	}
	switch to {
	case ir.TyF64:
		return ir.FloatRVal(v.AsF64())
	case ir.TyI8:
		return ir.IntRVal(int64(int8(i)))
	case ir.TyU8:
		return ir.IntRVal(i & 0xFF)
	case ir.TyI16:
		return ir.IntRVal(int64(int16(i)))
	case ir.TyU16:
		return ir.IntRVal(i & 0xFFFF)
	case ir.TyI32:
		return ir.IntRVal(int64(int32(i)))
	case ir.TyU32:
		return ir.IntRVal(i & 0xFFFF_FFFF)
	case ir.TyI64, ir.TyU64:
		return ir.IntRVal(i)
	default: // TyPtr
		return v
	}
}

// ---- primitives ----

func (o *Oracle) execPrim(prim ir.Prim, a []ir.RVal, width ir.Ty, m *mem) (ir.RVal, error) {
	var res int64
	switch prim.Kind {
	case ir.PrimStdWrite:
		n := a[2].AsI64()
		if n < 0 {
			n = 0
		}
		switch a[0].AsI64() {
		case 1:
			m.out = append(m.out, m.readBytes(uint64(a[1].AsI64()), int(n))...)
			res = n
		case 2: // stderr: a side channel, not part of captured output
			res = n
		default:
			res = -1
		}
	case ir.PrimMAlloc:
		res = int64(m.allocHeap(a[0].AsI64()))
	case ir.PrimFree:
		res = 0
	case ir.PrimMSize:
		res = int64(m.heapSizes[uint64(a[0].AsI64())])
	case ir.PrimHeapExtend:
		// HeapExtend(ptr, old, newsz): grow the last heap block in place, else return
		// NULL so ReAlloc falls back to allocate-copy-free.
		ptr := uint64(a[0].AsI64())
		newsz := a[2].AsI64()
		if newsz < 0 {
			newsz = 0
		}
		oldsz, ok := m.heapSizes[ptr]
		if !ok {
			old := a[1].AsI64()
			if old < 0 {
				old = 0
			}
			oldsz = uint64(old)
		}
		if ptr >= heapBase && ptr+oldsz == heapBase+uint64(len(m.heap)) {
			newEnd := int(ptr-heapBase) + int(newsz)
			if len(m.heap) < newEnd {
				m.heap = append(m.heap, make([]byte, newEnd-len(m.heap))...)
			}
			m.heapSizes[ptr] = uint64(newsz)
			res = int64(ptr)
		} else {
			res = 0
		}
	// ---- clock / time (impure) ----
	case ir.PrimUnixNS:
		res = time.Now().UnixNano()
	case ir.PrimNanoNS:
		res = time.Since(oracleStart).Nanoseconds()
	case ir.PrimCpuNS:
		res = cpuNS()
	case ir.PrimSleep:
		ns := a[0].AsI64()
		if ns > 0 {
			time.Sleep(time.Duration(ns))
		}
		res = 0
	// ---- fd I/O (impure: a thin emulator over os / net) ----
	case ir.PrimOpen:
		res = o.primOpen(a, m)
	case ir.PrimLSeek:
		res = -1
		if whence := a[2].AsI64(); whence >= 0 && whence <= 2 {
			if obj, ok := m.fds[a[0].AsI64()]; ok && obj.kind == fdFile {
				if p, err := obj.file.Seek(a[1].AsI64(), int(whence)); err == nil {
					res = p
				}
			}
		}
	case ir.PrimWrite:
		n := a[2].AsI64()
		if n < 0 {
			n = 0
		}
		buf := m.readBytes(uint64(a[1].AsI64()), int(n))
		res = -1
		if obj, ok := m.fds[a[0].AsI64()]; ok {
			switch obj.kind {
			case fdTCP:
				if w, err := obj.conn.Write(buf); err == nil {
					res = int64(w)
				}
			case fdFile:
				if w, err := obj.file.Write(buf); err == nil {
					res = int64(w)
				}
			}
		}
	case ir.PrimRead:
		res = o.primRead(a, m)
	case ir.PrimClose:
		if obj, ok := m.fds[a[0].AsI64()]; ok {
			if obj.file != nil {
				obj.file.Close()
			}
			if obj.conn != nil {
				obj.conn.Close()
			}
			delete(m.fds, a[0].AsI64())
		}
		res = 0
	// ---- sockets (impure) ----
	case ir.PrimSocket:
		fd := m.nextFd
		m.nextFd++
		m.fds[fd] = &fdObj{kind: fdPendingSocket}
		res = fd
	case ir.PrimConnect:
		sa := m.readBytes(uint64(a[1].AsI64()), 16) // sockaddr_in
		port := uint16(sa[2])<<8 | uint16(sa[3])
		addr := fmt.Sprintf("%d.%d.%d.%d:%d", sa[4], sa[5], sa[6], sa[7], port)
		res = -1
		if obj, ok := m.fds[a[0].AsI64()]; ok && obj.kind == fdPendingSocket {
			if conn, err := net.Dial("tcp", addr); err == nil {
				m.fds[a[0].AsI64()] = &fdObj{kind: fdTCP, conn: conn}
				res = 0
			}
		}
	// ---- filesystem mutation / working directory (impure) ----
	case ir.PrimRemove:
		res = fsResult(os.Remove(string(m.readCstr(uint64(a[0].AsI64())))))
	case ir.PrimRename:
		old := string(m.readCstr(uint64(a[0].AsI64())))
		nw := string(m.readCstr(uint64(a[1].AsI64())))
		res = fsResult(os.Rename(old, nw))
	case ir.PrimMkdir:
		p := string(m.readCstr(uint64(a[0].AsI64())))
		res = fsResult(os.Mkdir(p, os.FileMode(uint32(a[1].AsI64())&0o7777)))
	case ir.PrimChdir:
		res = fsResult(os.Chdir(string(m.readCstr(uint64(a[0].AsI64())))))
	case ir.PrimGetcwd:
		res = o.primGetcwd(a, m)
	// ---- process / identity (impure) ----
	case ir.PrimGetpid:
		res = int64(os.Getpid())
	case ir.PrimGetppid:
		res = int64(os.Getppid())
	case ir.PrimGetuid:
		res = int64(os.Getuid())
	case ir.PrimGetgid:
		res = int64(os.Getgid())
	case ir.PrimGettid:
		// Threads run synchronously, so the process id is a stable, valid thread id.
		res = int64(os.Getpid())
	case ir.PrimExit:
		v := a[0].AsI64()
		m.exit = &v
		return ir.RVal{}, errExit
	case ir.PrimSystem:
		res = o.primSystem(a, m)
	// ---- threads (run synchronously: body now, return stashed for Join) ----
	case ir.PrimThread:
		f := o.funcAt(uint64(a[0].AsI64()))
		if f == nil {
			return ir.RVal{}, errors.New("Thread: not a function pointer")
		}
		out, err := o.execFunc(f, []ir.RVal{a[1]}, m)
		var rv int64
		switch {
		case err != nil:
			// A ThreadExit(ret) inside the body unwinds to here: the spawn catches it
			// as the thread's join value (thrd_exit semantics).
			if m.threadExit != nil {
				rv = *m.threadExit
				m.threadExit = nil
			} else {
				return ir.RVal{}, err
			}
		case out.threw:
			rv = 0
		case out.hasVal:
			rv = out.val.AsI64()
		}
		handle := m.nextThread
		m.nextThread++
		m.threadResults[handle] = rv
		res = handle
	case ir.PrimJoin:
		h := a[0].AsI64()
		rv := m.threadResults[h]
		delete(m.threadResults, h)
		res = rv
	case ir.PrimThreadYield:
		runtime.Gosched()
		res = 0
	case ir.PrimThreadExit:
		v := a[0].AsI64()
		m.threadExit = &v
		return ir.RVal{}, errThreadExit
	case ir.PrimThreadDetach:
		// Detach forgets the stashed result: the handle can no longer be joined.
		delete(m.threadResults, a[0].AsI64())
		res = 0
	// ---- atomics (single-threaded RMW; threads run synchronously) ----
	case ir.PrimFutexWait, ir.PrimFutexWake:
		res = 0
	case ir.PrimFutexWaitNs:
		// No real thread could wake a sleep here, so a timed wait resolves at once: a
		// timeout when the value still matches, else EAGAIN ("value changed").
		cur := int64(binary.LittleEndian.Uint32(m.readBytes(uint64(a[0].AsI64()), 4)))
		if cur == a[1].AsI64()&0xFFFF_FFFF {
			res = -110 // -ETIMEDOUT
		} else {
			res = -11 // -EAGAIN
		}
	case ir.PrimAtomicLoad, ir.PrimAtomicStore, ir.PrimAtomicAdd, ir.PrimAtomicSwap, ir.PrimAtomicCas:
		res = execAtomic(prim.Kind, a, width, m)
	// ---- Win32 (<windows.hc>, modeled over os; HANDLE == fd) ----
	case ir.PrimWinCall:
		res = o.execWincall(prim.WinFunc, a, m)
	default:
		return ir.RVal{}, fmt.Errorf("primitive not yet interpreted: %d", prim.Kind)
	}
	return ir.IntRVal(res), nil
}

func (o *Oracle) primOpen(a []ir.RVal, m *mem) int64 {
	path := string(m.readCstr(uint64(a[0].AsI64())))
	flags := a[1].AsI64()
	var oflag int
	switch flags & 0b11 {
	case 0:
		oflag = os.O_RDONLY
	case 1:
		oflag = os.O_WRONLY
	default:
		oflag = os.O_RDWR
	}
	if flags&0x40 != 0 { // O_CREAT
		oflag |= os.O_CREATE
	}
	if flags&0x200 != 0 { // O_TRUNC
		oflag |= os.O_TRUNC
	}
	if flags&0x400 != 0 { // O_APPEND
		oflag |= os.O_APPEND
	}
	var perm os.FileMode
	if flags&0x40 != 0 {
		perm = os.FileMode(uint32(a[2].AsI64()) & 0o7777)
	}
	f, err := os.OpenFile(path, oflag, perm)
	if err != nil {
		return -normErrno(rawErrno(err))
	}
	fd := m.nextFd
	m.nextFd++
	m.fds[fd] = &fdObj{kind: fdFile, file: f}
	return fd
}

func (o *Oracle) primRead(a []ir.RVal, m *mem) int64 {
	n := a[2].AsI64()
	if n < 0 {
		n = 0
	}
	buf := make([]byte, n)
	var r io.Reader
	if fd := a[0].AsI64(); fd == 0 {
		r = m.input
	} else if obj, ok := m.fds[fd]; ok {
		switch obj.kind {
		case fdTCP:
			r = obj.conn
		case fdFile:
			r = obj.file
		}
	}
	if r == nil {
		return -1
	}
	// Go reports end-of-input as io.EOF (possibly with a partial count); treat that
	// as a short read, so fold EOF into success.
	cnt, err := r.Read(buf)
	if err != nil && err != io.EOF {
		return -1
	}
	m.writeBytes(uint64(a[1].AsI64()), buf[:cnt])
	return int64(cnt)
}

func (o *Oracle) primGetcwd(a []ir.RVal, m *mem) int64 {
	capN := a[1].AsI64()
	if capN < 0 {
		capN = 0
	}
	dir, err := os.Getwd()
	if err != nil {
		return -normErrno(rawErrno(err))
	}
	b := append([]byte(dir), 0)
	if int64(len(b)) > capN {
		return -34 // -ERANGE
	}
	m.writeBytes(uint64(a[0].AsI64()), b)
	return 0
}

func (o *Oracle) primSystem(a []ir.RVal, m *mem) int64 {
	// `sh -c cmd`, like the native targets. The child's stdout is captured and appended
	// to the program's output so interp and native agree on the observable bytes; its
	// stderr stays a side channel. Exit code 0–255, or -1 on abnormal exit.
	cmdStr := string(m.readCstr(uint64(a[0].AsI64())))
	out, err := exec.Command("/bin/sh", "-c", cmdStr).Output()
	m.out = append(m.out, out...)
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return int64(ee.ExitCode())
	}
	return -normErrno(rawErrno(err))
}

// execAtomic is a single-threaded atomic read-modify-write of the width-sized scalar at
// a[0]. Threads run synchronously, so there is no contention; the load/store widths and
// extensions match the native hardware-atomic lowering.
func execAtomic(kind ir.PrimKind, a []ir.RVal, width ir.Ty, m *mem) int64 {
	addr := uint64(a[0].AsI64())
	old := m.load(addr, width).AsI64()
	switch kind {
	case ir.PrimAtomicLoad:
		return old
	case ir.PrimAtomicStore:
		m.store(addr, width, ir.IntRVal(a[1].AsI64()))
		return 0
	case ir.PrimAtomicAdd:
		m.store(addr, width, ir.IntRVal(old+a[1].AsI64()))
		return m.load(addr, width).AsI64() // the new (stored-width) value
	case ir.PrimAtomicSwap:
		m.store(addr, width, ir.IntRVal(a[1].AsI64()))
		return old
	case ir.PrimAtomicCas:
		if old == a[1].AsI64() {
			m.store(addr, width, ir.IntRVal(a[2].AsI64()))
		}
		return old
	default:
		return 0
	}
}

// execWincall models a Win32 function from <windows.hc> over the same fd table the POSIX
// fd primitives use — a HANDLE is an fd integer. File data round-trips identically; only
// handle/error/pid values (never compared against a real Windows host) differ.
// Out-parameters are written through the caller's pointer.
func (o *Oracle) execWincall(fn string, a []ir.RVal, m *mem) int64 {
	const (
		genericRead  int64 = 0x8000_0000
		genericWrite int64 = 0x4000_0000
	)
	switch fn {
	case "CreateFileA":
		path := string(m.readCstr(uint64(a[0].AsI64())))
		access := a[1].AsI64()
		var flag int
		switch {
		case access&genericRead != 0 && access&genericWrite != 0:
			flag = os.O_RDWR
		case access&genericWrite != 0:
			flag = os.O_WRONLY
		default:
			flag = os.O_RDONLY
		}
		switch a[4].AsI64() { // disposition
		case 1: // CREATE_NEW
			flag |= os.O_CREATE | os.O_EXCL
		case 2: // CREATE_ALWAYS
			flag |= os.O_CREATE | os.O_TRUNC
		case 4: // OPEN_ALWAYS
			flag |= os.O_CREATE
		case 5: // TRUNCATE_EXISTING
			flag |= os.O_TRUNC
		}
		f, err := os.OpenFile(path, flag, 0o666)
		if err != nil {
			m.lastError = uint32(rawErrno(err))
			return -1 // INVALID_HANDLE_VALUE
		}
		fd := m.nextFd
		m.nextFd++
		m.fds[fd] = &fdObj{kind: fdFile, file: f}
		return fd // the HANDLE
	case "WriteFile":
		n := a[2].AsI64()
		if n < 0 {
			n = 0
		}
		buf := m.readBytes(uint64(a[1].AsI64()), int(n))
		obj, ok := m.fds[a[0].AsI64()]
		if !ok || (obj.kind != fdFile && obj.kind != fdTCP) {
			m.lastError = 6 // ERROR_INVALID_HANDLE
			return 0
		}
		var w int
		var err error
		if obj.kind == fdFile {
			w, err = obj.file.Write(buf)
		} else {
			w, err = obj.conn.Write(buf)
		}
		if err != nil {
			return 0
		}
		m.writeBytes(uint64(a[3].AsI64()), u32le(uint32(w)))
		return 1 // BOOL TRUE
	case "ReadFile":
		n := a[2].AsI64()
		if n < 0 {
			n = 0
		}
		buf := make([]byte, n)
		obj, ok := m.fds[a[0].AsI64()]
		if !ok || (obj.kind != fdFile && obj.kind != fdTCP) {
			m.lastError = 6
			return 0
		}
		var cnt int
		var err error
		if obj.kind == fdFile {
			cnt, err = obj.file.Read(buf)
		} else {
			cnt, err = obj.conn.Read(buf)
		}
		if err != nil && err != io.EOF {
			return 0
		}
		m.writeBytes(uint64(a[1].AsI64()), buf[:cnt])
		m.writeBytes(uint64(a[3].AsI64()), u32le(uint32(cnt)))
		return 1
	case "SetFilePointerEx":
		method := a[3].AsI64()
		if method < 0 || method > 2 {
			return 0
		}
		obj, ok := m.fds[a[0].AsI64()]
		if !ok || obj.kind != fdFile {
			return 0
		}
		p, err := obj.file.Seek(a[1].AsI64(), int(method))
		if err != nil {
			return 0
		}
		if a[2].AsI64() != 0 { // lpNewFilePointer may be NULL
			m.writeBytes(uint64(a[2].AsI64()), u64le(uint64(p)))
		}
		return 1
	case "GetFileSizeEx":
		obj, ok := m.fds[a[0].AsI64()]
		if !ok || obj.kind != fdFile {
			return 0
		}
		st, err := obj.file.Stat()
		if err != nil {
			return 0
		}
		m.writeBytes(uint64(a[1].AsI64()), u64le(uint64(st.Size())))
		return 1
	case "CloseHandle":
		if obj, ok := m.fds[a[0].AsI64()]; ok {
			if obj.file != nil {
				obj.file.Close()
			}
			if obj.conn != nil {
				obj.conn.Close()
			}
			delete(m.fds, a[0].AsI64())
		}
		return 1
	case "GetLastError":
		return int64(m.lastError)
	case "GetCurrentProcessId":
		return int64(os.Getpid())
	case "RegCreateKeyExA":
		// RegCreateKeyExA(key, subkey, _, class, options, sam, sec, &result, &disp).
		parent, ok := m.regOpen[a[0].AsI64()]
		if !ok {
			return 6
		}
		full := parent + "\\" + string(m.readCstr(uint64(a[1].AsI64())))
		handle := m.nextHkey
		m.nextHkey++
		m.regOpen[handle] = full
		m.writeBytes(uint64(a[7].AsI64()), u64le(uint64(handle))) // *result = HKEY
		if a[8].AsI64() != 0 {
			m.writeBytes(uint64(a[8].AsI64()), u32le(1)) // REG_CREATED_NEW_KEY
		}
		return 0 // ERROR_SUCCESS
	case "RegSetValueExA":
		// RegSetValueExA(key, name, _, type, data, cbdata).
		path, ok := m.regOpen[a[0].AsI64()]
		if !ok {
			return 6
		}
		name := string(m.readCstr(uint64(a[1].AsI64())))
		n := a[5].AsI64()
		if n < 0 {
			n = 0
		}
		data := m.readBytes(uint64(a[4].AsI64()), int(n))
		m.regValues[regKey{path, name}] = regVal{bytes: data, ty: uint32(a[3].AsI64())}
		return 0
	case "RegQueryValueExA":
		// RegQueryValueExA(key, name, _, &type, data, &cbdata). cbdata is in/out.
		path, ok := m.regOpen[a[0].AsI64()]
		if !ok {
			return 6
		}
		name := string(m.readCstr(uint64(a[1].AsI64())))
		val, ok := m.regValues[regKey{path, name}]
		if !ok {
			return 2 // ERROR_FILE_NOT_FOUND
		}
		if a[3].AsI64() != 0 {
			m.writeBytes(uint64(a[3].AsI64()), u32le(val.ty)) // *type
		}
		capN := binary.LittleEndian.Uint32(m.readBytes(uint64(a[5].AsI64()), 4))
		m.writeBytes(uint64(a[5].AsI64()), u32le(uint32(len(val.bytes)))) // *cbdata = actual
		if a[4].AsI64() != 0 {                                            // data buffer given
			if uint32(len(val.bytes)) > capN {
				return 234 // ERROR_MORE_DATA
			}
			m.writeBytes(uint64(a[4].AsI64()), val.bytes)
		}
		return 0
	case "RegCloseKey":
		// Predefined roots (negative handles) stay open; close only opened keys.
		if a[0].AsI64() >= 0 {
			delete(m.regOpen, a[0].AsI64())
		}
		return 0
	case "RegDeleteKeyA":
		// RegDeleteKeyA(key, subkey) — drop the subkey and its values.
		parent, ok := m.regOpen[a[0].AsI64()]
		if !ok {
			return 6
		}
		full := parent + "\\" + string(m.readCstr(uint64(a[1].AsI64())))
		prefix := full + "\\"
		for k := range m.regValues {
			if k.path == full || strings.HasPrefix(k.path, prefix) {
				delete(m.regValues, k)
			}
		}
		return 0
	default:
		// win_import gates the set, so this is unreachable for a real call.
		return 0
	}
}

// ---- OS shims ----

// fsResult maps a Go fs error to the fd/fs syscall contract: 0 on success, -errno
// (Linux-normalised) on failure.
func fsResult(err error) int64 {
	if err == nil {
		return 0
	}
	return -normErrno(rawErrno(err))
}

// rawErrno pulls the host errno out of a Go error, defaulting to ENOENT (2) like the
// reference's unwrap_or(2).
func rawErrno(err error) int64 {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return int64(errno)
	}
	return 2
}

// darwinToLinuxErrno are the (darwin, linux) errno remaps for the codes that can reach a
// -errno return on the Darwin backend's filesystem ops. The majority already agree; only
// these few differ. Both this interpreter and the AArch64 Darwin backend read the same
// table, so they cannot drift.
var darwinToLinuxErrno = [...][2]int64{
	{35, 11}, // EAGAIN / EWOULDBLOCK
	{11, 35}, // EDEADLK
	{63, 36}, // ENAMETOOLONG
	{62, 40}, // ELOOP
	{66, 39}, // ENOTEMPTY
}

// normErrno translates a host errno to the Linux-canonical numbering the <errno.hc>
// constants use. On Linux it is the identity; on macOS the differing codes are remapped.
func normErrno(raw int64) int64 {
	if runtime.GOOS == "darwin" {
		for _, p := range darwinToLinuxErrno {
			if p[0] == raw {
				return p[1]
			}
		}
	}
	return raw
}

// cpuNS is process CPU time in nanoseconds (CpuNS), via getrusage(RUSAGE_SELF): user +
// system time. Returns 0 where getrusage is unavailable.
func cpuNS() int64 {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	u := int64(ru.Utime.Sec)*1_000_000_000 + int64(ru.Utime.Usec)*1000
	s := int64(ru.Stime.Sec)*1_000_000_000 + int64(ru.Stime.Usec)*1000
	return u + s
}

func u32le(v uint32) []byte {
	b := make([]byte, 4)
	binary.LittleEndian.PutUint32(b, v)
	return b
}

func u64le(v uint64) []byte {
	b := make([]byte, 8)
	binary.LittleEndian.PutUint64(b, v)
	return b
}
