package arm64

import "github.com/adam-soph/solomon/hcc/ir"

// frame is the stack layout for one function. Every SSA vreg has a home 8-byte
// cell here; the register allocator keeps a vreg in a register when it can and
// falls back to this cell when it spills. IR slots (arrays, address-taken locals)
// always live here.
//
// Layout from the post-prologue SP upward:
//
//	[0, outArgs)         outgoing stack arguments for calls we make
//	[outArgs, +slots)    the function's IR slots (allocas, params, temps)
//	[.., +vregs)         one 8-byte home cell per SSA vreg
//	[.., +try)           exception landing-pad stack (count + pads), if any
//	[.., +callee)        saved callee-saved registers, if any
type frame struct {
	size     int   // total frame bytes (16-aligned); the prologue `sub sp,sp,#size`
	outArgs  int   // bytes reserved at [sp,#0] for outgoing stack args
	slotOff  []int // per SlotId, byte offset from SP
	vregBase int   // byte offset from SP of the vreg area

	// Exception landing-pad stack (present when the function has try regions): a
	// count cell followed by one 8-byte pad-address cell per nesting level.
	tryCountOff int
	tryArrayOff int

	// calleeOff is the base offset of the callee-saved-register spill area.
	calleeOff int
}

func (fr frame) vreg(v ir.Vreg) int    { return fr.vregBase + int(v)*8 }
func (fr frame) slot(id ir.SlotId) int { return fr.slotOff[id] }

func alignUp(x, a int) int {
	if a < 1 {
		a = 1
	}
	return (x + a - 1) / a * a
}

func buildFrame(f *ir.Func, outArgs, nTry, nCalleeSave int) frame {
	fr := frame{outArgs: outArgs}
	cur := outArgs
	fr.slotOff = make([]int, len(f.Slots))
	for i, s := range f.Slots {
		cur = alignUp(cur, int(s.Align))
		fr.slotOff[i] = cur
		cur += int(s.Size)
	}
	cur = alignUp(cur, 8)
	fr.vregBase = cur
	cur += int(f.NVregs) * 8
	if nTry > 0 {
		fr.tryCountOff = cur
		fr.tryArrayOff = cur + 8
		cur += 8 + nTry*8
	}
	fr.calleeOff = cur
	cur += nCalleeSave * 8
	fr.size = alignUp(cur, 16)
	return fr
}
