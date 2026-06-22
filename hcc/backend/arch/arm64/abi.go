package arm64

import "github.com/adam-soph/solomon/hcc/ir"

// AAPCS64 (the Apple/Arm 64-bit calling convention) as far as this backend uses
// it: integer/pointer arguments fill x0..x7, floating-point arguments fill
// d0..d7, and anything past that goes on the stack. By-value aggregates are
// passed by address (the IR has already chosen ArgTyAggAddr), so they travel in
// an integer register like any pointer. An aggregate return uses the indirect
// result register x8.
//
// Note: HolyC's own variadic calls do NOT use the C variadic ABI; lowering packs
// the variadic arguments into a buffer, so this classifier only ever sees the
// fixed arguments.

const numIntArgRegs = 8
const numFpArgRegs = 8

// argLoc says where one argument is passed.
type argLoc struct {
	isFloat  bool
	inReg    bool
	reg      Reg // integer register (X0..X7) or fp index (0..7 -> d0..d7)
	stackOff int // byte offset within the outgoing-args area when !inReg
}

// classifyArgs assigns each argument a location and returns the total outgoing
// stack bytes required.
func classifyArgs(args []ir.ArgTy) (locs []argLoc, stackBytes int) {
	return classifyArgsFrom(args, 0)
}

// classifyArgsFrom is classifyArgs with the integer register count pre-advanced
// by nInt0. A by-value aggregate return consumes the leading integer register
// (x0) for the hidden $sret pointer, so the caller classifies the real arguments
// starting at x1.
func classifyArgsFrom(args []ir.ArgTy, nInt0 int) (locs []argLoc, stackBytes int) {
	locs = make([]argLoc, len(args))
	nInt, nFp := nInt0, 0
	for i, a := range args {
		if a.Kind == ir.ArgTyFloat {
			if nFp < numFpArgRegs {
				locs[i] = argLoc{isFloat: true, inReg: true, reg: Reg(nFp)}
				nFp++
			} else {
				locs[i] = argLoc{isFloat: true, stackOff: stackBytes}
				stackBytes += 8
			}
			continue
		}
		if nInt < numIntArgRegs {
			locs[i] = argLoc{inReg: true, reg: X0 + Reg(nInt)}
			nInt++
		} else {
			locs[i] = argLoc{stackOff: stackBytes}
			stackBytes += 8
		}
	}
	return locs, stackBytes
}
