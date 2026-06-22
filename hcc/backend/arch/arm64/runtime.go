package arm64

import "github.com/adam-soph/solomon/hcc/ir"

// This file lowers HolyC primitive intrinsics (ir.PrimInst) to calls into
// libSystem, the OS's stable libc. Each primitive becomes an eagerly-bound import
// invoked through the GOT. The behavioral contract is the oracle: a primitive
// must produce the same observable effect the interpreter does.

// callLib loads up to eight integer/pointer arguments into x0..x7 and calls the
// libSystem import sym, storing the x0 result into dst if non-nil.
func (fg *funcGen) callLib(sym string, args []ir.Val, dst *ir.Vreg) {
	a := fg.pg.asm
	if len(args) > numIntArgRegs {
		fg.fail("libcall %s: %d args exceeds register count", sym, len(args))
		return
	}
	// Route arguments through their slots so the moves into x0..xN are independent.
	fg.spillArgSources(args...)
	for k, v := range args {
		fg.loadVal(v, X0+Reg(k))
	}
	a.CallImport(fg.pg.importIndex(sym))
	if dst != nil {
		fg.writeFrom(*dst, X0)
	}
}

// emitOpen implements Open(path, flags, mode). HolyC passes Linux-style open
// flags; Darwin numbers O_CREAT/O_TRUNC/O_APPEND differently, so they are remapped
// (matching the oracle's primOpen) before calling open(2). Failure is reported as
// -normErrno(errno) via the errno helper.
func (fg *funcGen) emitOpen(i *ir.PrimInst) {
	a := fg.pg.asm
	if len(i.Args) < 2 {
		fg.fail("Open: expected >=2 args, got %d", len(i.Args))
		return
	}
	fg.spillArgSources(i.Args...)
	fg.loadVal(i.Args[0], X0) // path
	fg.loadVal(i.Args[1], rC) // Linux flags (kept in rC across the translation)
	a.MovImm(rA, 3)
	a.emit(encAndReg(true, X1, rC, rA)) // x1 = access mode (low 2 bits, same on both)
	transBit := func(linuxMask, darwinMask uint64) {
		a.MovImm(rB, linuxMask)
		a.emit(encAndReg(true, rB, rC, rB)) // rB = flags & linuxMask
		a.MovImm(rA, darwinMask)
		a.emit(encOrrReg(true, rA, X1, rA))       // rA = x1 | darwinMask
		a.emit(encSubsReg(true, XZR, rB, XZR))    // cmp rB, #0
		a.emit(encCsel(true, X1, rA, X1, condNE)) // x1 = (flag set)? x1|darwinMask : x1
	}
	transBit(0x40, 0x200)  // O_CREAT
	transBit(0x200, 0x400) // O_TRUNC
	transBit(0x400, 0x8)   // O_APPEND
	// open(2) is variadic (`int open(path, oflag, ...)`); on Apple's arm64 ABI the
	// variadic mode argument is passed on the stack, not in x2.
	if len(i.Args) >= 3 {
		fg.loadVal(i.Args[2], IP0) // mode
	} else {
		a.MovImm(IP0, 0)
	}
	a.emit(encStr64(IP0, SP, 0)) // [sp, #0] = mode
	a.CallImport(fg.pg.importIndex("_open"))
	fg.callFunc(errnoFixupName)
	if i.Dst != nil {
		fg.writeFrom(*i.Dst, X0)
	}
}

// callLibErrno is callLib for filesystem ops whose failure the oracle reports as
// -normErrno(errno): after the libSystem call it runs the @errno_fixup helper,
// which turns a -1/errno result into the oracle's negative, Linux-normalized code.
func (fg *funcGen) callLibErrno(sym string, args []ir.Val, dst *ir.Vreg) {
	if len(args) > numIntArgRegs {
		fg.fail("libcall %s: %d args exceeds register count", sym, len(args))
		return
	}
	fg.spillArgSources(args...)
	for k, v := range args {
		fg.loadVal(v, X0+Reg(k))
	}
	fg.pg.asm.CallImport(fg.pg.importIndex(sym))
	fg.callFunc(errnoFixupName)
	if dst != nil {
		fg.writeFrom(*dst, X0)
	}
}

func (fg *funcGen) emitPrim(i *ir.PrimInst) {
	switch i.Prim.Kind {
	case ir.PrimStdWrite:
		// StdWrite(fd, buf, count) -> write(2).
		fg.callLib("_write", i.Args, i.Dst)
	case ir.PrimExit:
		// Exit(code) -> exit(3). Output is unbuffered (raw write), so nothing to flush.
		fg.callLib("_exit", fg.firstArgs(i, 1), i.Dst)
	case ir.PrimMAlloc:
		fg.callLib("_malloc", fg.firstArgs(i, 1), i.Dst)
	case ir.PrimFree:
		fg.callLib("_free", fg.firstArgs(i, 1), i.Dst)
	case ir.PrimMSize:
		fg.callLib("_malloc_size", fg.firstArgs(i, 1), i.Dst)
	case ir.PrimGetpid:
		fg.callLib("_getpid", nil, i.Dst)
	case ir.PrimGetppid:
		fg.callLib("_getppid", nil, i.Dst)
	case ir.PrimGetuid:
		fg.callLib("_getuid", nil, i.Dst)
	case ir.PrimGetgid:
		fg.callLib("_getgid", nil, i.Dst)
	case ir.PrimOpen:
		fg.emitOpen(i)
	case ir.PrimRead:
		fg.callLib("_read", i.Args, i.Dst) // returns bytes or -1, like the oracle
	case ir.PrimWrite:
		fg.callLib("_write", i.Args, i.Dst)
	case ir.PrimClose:
		fg.callLibErrno("_close", i.Args, i.Dst)
	case ir.PrimLSeek:
		fg.callLibErrno("_lseek", i.Args, i.Dst)
	case ir.PrimRemove:
		fg.callLibErrno("_unlink", fg.firstArgs(i, 1), i.Dst)
	case ir.PrimRename:
		fg.callLibErrno("_rename", i.Args, i.Dst)
	case ir.PrimChdir:
		fg.callLibErrno("_chdir", fg.firstArgs(i, 1), i.Dst)
	case ir.PrimGetcwd:
		fg.callLib("_getcwd", i.Args, i.Dst)
	case ir.PrimSystem:
		fg.callLib("_system", fg.firstArgs(i, 1), i.Dst)
	case ir.PrimAtomicLoad, ir.PrimAtomicStore, ir.PrimAtomicAdd, ir.PrimAtomicSwap, ir.PrimAtomicCas:
		fg.emitAtomic(i)
	case ir.PrimThread:
		fg.emitThread(i)
	case ir.PrimJoin:
		fg.emitJoin(i)
	case ir.PrimGettid:
		// Synchronous threads: the thread id is the (stable) process id.
		fg.callLib("_getpid", nil, i.Dst)
	case ir.PrimThreadYield:
		if i.Dst != nil {
			fg.pg.asm.MovImm(X0, 0)
			fg.storeVreg(*i.Dst, X0)
		}
	default:
		fg.fail("primitive %d not yet supported", i.Prim.Kind)
	}
}

// emitAtomic implements the atomic intrinsics. Native code runs single-threaded
// and deterministic (threads run synchronously), so an atomic is a plain
// load/op/store at the pointee width, matching the oracle's execAtomic.
func (fg *funcGen) emitAtomic(i *ir.PrimInst) {
	a := fg.pg.asm
	w := ir.TyI64
	if i.Width != nil {
		w = *i.Width
	}
	fg.readInto(i.Args[0], rA) // rA = p
	fg.loadWidth(rB, rA, w)    // rB = old = *p
	result := rB               // most variants return the old value
	switch i.Prim.Kind {
	case ir.PrimAtomicLoad:
		// result is old.
	case ir.PrimAtomicStore:
		fg.readInto(i.Args[1], rC)
		fg.storeWidth(rC, rA, w)
		result = XZR // returns 0
	case ir.PrimAtomicAdd:
		fg.readInto(i.Args[1], rC)
		a.emit(encAddReg(true, rC, rB, rC)) // new = old + delta
		fg.storeWidth(rC, rA, w)
		fg.loadWidth(rB, rA, w) // return the stored-width new value
	case ir.PrimAtomicSwap:
		fg.readInto(i.Args[1], rC)
		fg.storeWidth(rC, rA, w) // *p = v; return old
	case ir.PrimAtomicCas:
		fg.readInto(i.Args[1], rC)                  // expected
		fg.readInto(i.Args[2], IP0)                 // desired
		a.emit(encSubsReg(true, XZR, rB, rC))       // cmp old, expected
		a.emit(encCsel(true, IP1, IP0, rB, condEQ)) // IP1 = (old==exp)? des : old
		fg.storeWidth(IP1, rA, w)
		// return old (rB)
	}
	if i.Dst != nil {
		fg.writeFrom(*i.Dst, result)
	}
}

// emitThread runs a spawned body synchronously and stashes its result under a
// fresh handle, mirroring the oracle (Thread runs the body now; Join reads the
// result). a[0] is the function pointer, a[1] the argument.
func (fg *funcGen) emitThread(i *ir.PrimInst) {
	a := fg.pg.asm
	fg.spillArgSources(i.Args[0], i.Args[1])
	fg.loadVal(i.Args[1], X0)  // arg (from slot)
	fg.loadVal(i.Args[0], IP0) // fn pointer (from slot)
	a.emit(encBlr(IP0))        // result in X0
	// handle = counter++; table[handle] = result.
	a.LeaData(rC, int64(fg.pg.threadCounterOff))
	a.emit(encLdr64(rB, rC, 0))        // rB = counter
	a.emit(encAddImm(true, rA, rB, 1)) // counter+1
	a.emit(encStr64(rA, rC, 0))
	a.LeaData(rC, int64(fg.pg.threadTableOff))
	a.emit(encAddRegLsl(rC, rC, rB, 3)) // &table[handle]
	a.emit(encStr64(X0, rC, 0))         // table[handle] = result
	if i.Dst != nil {
		fg.writeFrom(*i.Dst, rB) // return handle
	}
}

// emitJoin returns the stashed result for a thread handle.
func (fg *funcGen) emitJoin(i *ir.PrimInst) {
	a := fg.pg.asm
	fg.readInto(i.Args[0], rB) // handle
	a.LeaData(rC, int64(fg.pg.threadTableOff))
	a.emit(encAddRegLsl(rC, rC, rB, 3))
	a.emit(encLdr64(rA, rC, 0))
	if i.Dst != nil {
		fg.writeFrom(*i.Dst, rA)
	}
}

// firstArgs returns the first n args of a primitive (extra HolyC arguments such
// as an allocator task pointer are dropped for the libc mapping).
func (fg *funcGen) firstArgs(i *ir.PrimInst, n int) []ir.Val {
	if len(i.Args) < n {
		fg.fail("primitive %d: expected >=%d args, got %d", i.Prim.Kind, n, len(i.Args))
		return nil
	}
	return i.Args[:n]
}
