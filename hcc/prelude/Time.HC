// Time.HC — clocks, in nanoseconds. Compiler intrinsics (prototype + PrimInst); see
// Mem/MAllocFree.HC for the convention. Part of the always-resident prelude (see
// Lib.HC).

public I64 UnixNS();   // wall-clock since 1970 (CLOCK_REALTIME)
public I64 NanoNS();   // monotonic from an arbitrary origin (CLOCK_MONOTONIC)
public I64 CpuNS();    // process CPU time (CLOCK_PROCESS_CPUTIME_ID)
public U0  Sleep(I64 ns);
