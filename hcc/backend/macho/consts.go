// Package macho writes a finished, runnable Mach-O executable for arm64-darwin
// entirely in Go: no external assembler, linker, or toolchain.
//
// It consumes a fully laid-out [Image] — machine code, read-only string data,
// writable global data, the libSystem imports to bind, and the relocation sites
// to patch — and emits the mach header, load commands, segments, the dyld bind
// information, the symbol tables, and an ad-hoc code signature (mandatory on
// Apple Silicon). All intra-image addressing is PC-relative, so the result is a
// position-independent executable with no need for external relocations.
//
// The byte layout follows what Apple's linker and Go's own internal linker
// produce; the model for the ad-hoc signature is Go's cmd/internal/codesign.
package macho

// Mach-O magic and CPU identifiers (little-endian on arm64).
const (
	mhMagic64 = 0xfeedfacf

	cpuArchABI64  = 0x01000000
	cpuTypeARM    = 12
	cpuTypeARM64  = cpuArchABI64 | cpuTypeARM
	cpuSubARM64v8 = 0 // CPU_SUBTYPE_ARM64_ALL
)

// Mach-O file types.
const mhExecute = 0x2

// mach_header_64.flags bits.
const (
	mhNoUndefs = 0x1
	mhDyldLink = 0x4
	mhTwoLevel = 0x80
	mhPIE      = 0x200000
)

// Load command ids. LC_REQ_DYLD marks commands dyld must understand.
const (
	lcReqDyld = 0x80000000

	lcSegment64     = 0x19
	lcSymtab        = 0x2
	lcDysymtab      = 0xb
	lcLoadDylib     = 0xc
	lcLoadDylinker  = 0xe
	lcUUID          = 0x1b
	lcCodeSignature = 0x1d
	lcDyldInfoOnly  = 0x22 | lcReqDyld
	lcMain          = 0x28 | lcReqDyld
	lcBuildVersion  = 0x32
)

// VM protection bits.
const (
	vmProtRead    = 0x1
	vmProtWrite   = 0x2
	vmProtExecute = 0x4
)

// section_64.flags: type bits (low byte) and attribute bits (high bits).
const (
	sRegular               = 0x0
	sCStringLiterals       = 0x2
	sNonLazySymbolPointers = 0x6

	sAttrPureInstructions = 0x80000000
	sAttrSomeInstructions = 0x00000400
)

// nlist_64 symbol type bits.
const (
	nExt  = 0x01 // external symbol
	nUndf = 0x00 // undefined (n_sect == 0)
)

// dyld bind opcodes (the immediate is packed into the low nibble).
const (
	bindOpcodeDone                      = 0x00
	bindOpcodeSetDylibOrdinalImm        = 0x10
	bindOpcodeSetSymbolTrailingFlagsImm = 0x40
	bindOpcodeSetTypeImm                = 0x50
	bindOpcodeSetSegmentAndOffsetUleb   = 0x70
	bindOpcodeDoBind                    = 0x90
	bindTypePointer                     = 1

	// The low nibble of SET_SYMBOL_TRAILING_FLAGS_IMM holds BIND_SYMBOL_FLAGS
	// (weak-import / non-weak-definition). Our imports are ordinary strong
	// references, so the flags are zero.
	bindSymbolFlagsNone = 0
)

// LC_BUILD_VERSION platform.
const platformMacOS = 1

// Code-signing magic numbers and constants (these structures are big-endian).
const (
	csMagicEmbeddedSignature = 0xfade0cc0
	csMagicCodeDirectory     = 0xfade0c02

	csSlotCodeDirectory = 0

	csHashTypeSHA256 = 2
	csHashSizeSHA256 = 32

	csAdhoc = 0x2 // CodeDirectory flag: ad-hoc signed

	csExecSegMainBinary = 0x1

	cdVersionExecSeg = 0x20400 // supports the exec-segment fields

	csPageSizeLog2 = 12 // 4096-byte hash pages
	csPageSize     = 1 << csPageSizeLog2
)

// Segment/page alignment. arm64 macOS uses 16 KiB VM pages.
const (
	pageSize    = 0x4000
	textVMBase  = 0x100000000 // __TEXT load address (above the 4 GiB __PAGEZERO)
	pageZeroLen = 0x100000000
)

// libSystem is the one dylib we link; it is always present on macOS and provides
// the stable libc ABI (write, malloc, exit, ...). Ordinal 1 (first LC_LOAD_DYLIB).
const (
	libSystemPath    = "/usr/lib/libSystem.B.dylib"
	dyldPath         = "/usr/lib/dyld"
	libSystemOrdinal = 1
)
