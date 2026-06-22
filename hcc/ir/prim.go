package ir

// PrimKind identifies a primitive intrinsic, one per name in the intrinsics table.
// The printf family is deliberately absent: it is pure HolyC, lowered as ordinary
// Calls that bottom out at PrimStdWrite.
type PrimKind int

const (
	PrimStdWrite PrimKind = iota
	PrimMAlloc
	PrimFree
	PrimHeapExtend
	PrimMSize
	PrimUnixNS
	PrimNanoNS
	PrimCpuNS
	PrimSleep
	PrimOpen
	PrimLSeek
	PrimRead
	PrimWrite
	PrimClose
	PrimSocket
	PrimConnect
	PrimRemove
	PrimRename
	PrimMkdir
	PrimExit
	PrimSystem
	PrimGetpid
	PrimGetppid
	PrimGetuid
	PrimGetgid
	PrimChdir
	PrimGetcwd
	PrimGettid
	PrimThread
	PrimJoin
	PrimThreadYield
	PrimThreadExit
	PrimThreadDetach
	PrimAtomicLoad
	PrimAtomicStore
	PrimAtomicAdd
	PrimAtomicSwap
	PrimAtomicCas
	PrimFutexWait
	PrimFutexWake
	PrimFutexWaitNs
	// PrimWinCall is a Win32 import lowered to a kernel32 import + MS-x64 call on the
	// Windows backend. WinFunc carries the interned import name.
	PrimWinCall
)

// Prim is a primitive intrinsic. It is comparable (usable as a map key): WinFunc is
// set only for PrimWinCall.
type Prim struct {
	Kind    PrimKind
	WinFunc string
}

// PrimFromName maps a primitive intrinsic name to its Prim, or false if it is not a
// primitive. Win32 imports (PrimWinCall) require the intrinsics import table, which
// is not ported yet; lowering constructs those directly when targeting Windows.
func PrimFromName(name string) (Prim, bool) {
	var k PrimKind
	switch name {
	case "StdWrite":
		k = PrimStdWrite
	case "MAlloc":
		k = PrimMAlloc
	case "Free":
		k = PrimFree
	case "HeapExtend":
		k = PrimHeapExtend
	case "MSize":
		k = PrimMSize
	case "UnixNS":
		k = PrimUnixNS
	case "NanoNS":
		k = PrimNanoNS
	case "CpuNS":
		k = PrimCpuNS
	case "Sleep":
		k = PrimSleep
	case "Open":
		k = PrimOpen
	case "LSeek":
		k = PrimLSeek
	case "Read":
		k = PrimRead
	case "Write":
		k = PrimWrite
	case "Close":
		k = PrimClose
	case "Socket":
		k = PrimSocket
	case "Connect":
		k = PrimConnect
	case "Remove":
		k = PrimRemove
	case "Rename":
		k = PrimRename
	case "Mkdir":
		k = PrimMkdir
	case "Exit":
		k = PrimExit
	// C `_Exit`: the same primitive — only lowering treats the two names differently
	// (no AtExit-handler run before the raw exit).
	case "ExitRaw":
		k = PrimExit
	case "System":
		k = PrimSystem
	case "Getpid":
		k = PrimGetpid
	case "Getppid":
		k = PrimGetppid
	case "Getuid":
		k = PrimGetuid
	case "Getgid":
		k = PrimGetgid
	case "Chdir":
		k = PrimChdir
	case "Getcwd":
		k = PrimGetcwd
	case "Thread":
		k = PrimThread
	case "Join":
		k = PrimJoin
	case "ThreadYield":
		k = PrimThreadYield
	case "ThreadDetach":
		k = PrimThreadDetach
	case "ThreadExit":
		k = PrimThreadExit
	case "Gettid":
		k = PrimGettid
	case "AtomicLoad":
		k = PrimAtomicLoad
	case "AtomicStore":
		k = PrimAtomicStore
	case "AtomicAdd":
		k = PrimAtomicAdd
	case "AtomicSwap":
		k = PrimAtomicSwap
	case "AtomicCas":
		k = PrimAtomicCas
	case "FutexWait":
		k = PrimFutexWait
	case "FutexWaitNs":
		k = PrimFutexWaitNs
	case "FutexWake":
		k = PrimFutexWake
	default:
		return Prim{}, false
	}
	return Prim{Kind: k}, true
}
