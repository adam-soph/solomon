// Host/Atomic.HC — atomics on an I64 cell, and futex wait/wake. Compiler
// intrinsics; see Host/File.HC for the Host-layer and intrinsic conventions. Part
// of the always-resident prelude (see Lib.HC).

public I64 AtomicLoad(I64 *p);
public U0  AtomicStore(I64 *p, I64 v);
public I64 AtomicAdd(I64 *p, I64 delta);
public I64 AtomicSwap(I64 *p, I64 v);
public I64 AtomicCas(I64 *p, I64 expected, I64 desired);

public I64 FutexWait(I64 *addr, I64 expected);
public I64 FutexWake(I64 *addr, I64 n);
public I64 FutexWaitNs(I64 *addr, I64 expected, I64 ns);
