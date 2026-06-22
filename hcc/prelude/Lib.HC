// Lib.HC — the always-resident HolyC prelude, injected into every program so
// its definitions are in scope without an #include. TempleOS keeps the standard
// library resident; this file assembles that resident set.
//
// It is nothing but the boot order: an authored, explicit #include list, like
// TempleOS's MakeKernel.HC. Nothing is auto-pulled on demand — every program gets
// all of it, and unused code is dropped at emit time (whole-program DCE), not by
// selective loading. The user never #includes any of this.
//
// Order matters: HolyC is single-pass, so a name must be declared before use, and
// KConfig's macros must come first. Paths use the TempleOS "::" prefix (search this
// directory and each ancestor), anchoring at the prelude root.

#include "::/KConfig.HC"        // NULL / TRUE / FALSE
#include "::/KTask.HC"          // KTask (the CTask / exception context)
#include "::/Mem/MAllocFree.HC" // MAlloc Free MSize HeapExtend, ReAlloc CAlloc
#include "::/Time.HC"           // UnixNS NanoNS CpuNS Sleep
#include "::/StrPrint.HC"       // StdWrite, the %-formatter, Print / FPrint
#include "::/KClass.HC"         // CHashClass/CMemberLst, Class(), ClassRep — reflection
#include "::/Host/File.HC"      // Open Read Write Close, fs mutation, cwd
#include "::/Host/Net.HC"       // Socket Connect
#include "::/Host/Proc.HC"      // Exit System Getpid …
#include "::/Host/Thread.HC"    // Thread Join … Gettid
#include "::/Host/Atomic.HC"    // atomics + futex
