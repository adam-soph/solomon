// Package arm64 is the AArch64 code generator: it selects machine instructions
// from the SSA ir.Program, allocates registers, and encodes the result to raw
// machine code plus the relocation sites the macho writer patches. It emits no
// text assembly and invokes no external tool.
package arm64

// Reg is an AArch64 register number. GP registers are 0..30; 31 means SP in
// addressing/arithmetic contexts and the zero register elsewhere. FP registers
// (d0..d31 for F64) share the numbering in the float encoders.
type Reg uint32

const (
	X0 Reg = iota
	X1
	X2
	X3
	X4
	X5
	X6
	X7
	X8
	X9
	X10
	X11
	X12
	X13
	X14
	X15
	X16
	X17
	X18
	X19
	X20
	X21
	X22
	X23
	X24
	X25
	X26
	X27
	X28
	X29
	X30
	// 31 is SP or XZR depending on instruction.
)

const (
	SP  Reg = 31 // stack pointer (in addressing/arith contexts)
	XZR Reg = 31 // zero register (in data-processing contexts)
	FP      = X29
	LR      = X30
	// IP0/IP1 are the intra-procedure scratch registers; the indirect-call thunk
	// and constant materialization use IP0.
	IP0 = X16
	IP1 = X17
)
