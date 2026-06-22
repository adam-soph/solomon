// Loop-invariant code motion — an IR→IR optimization pass run by Lower (after
// lowering, before out-of-SSA). It is behavior-preserving, so the interpreter and
// the native backends, which consume the same optimized IR, agree.
//
// Hoist target. Rather than synthesize a preheader (which would require rewriting
// the header's phis), an invariant instruction is moved to the end of the loop
// header's immediate dominator — a block always outside the loop that dominates it,
// so the moved def still dominates all its in-loop uses. No new blocks, no phi
// surgery (SSA stays valid by construction).
//
// Safety. Only pure, non-trapping instructions are hoisted: arithmetic/bit ops (Bin
// except an integer Div/Mod, which could divide by an invariant zero a zero-trip
// loop would never reach), Un, Cast, Cmp, PtrAdd, and the address ops — never Store,
// Call/Prim/Mem* (effects). An instruction is hoisted only when every operand is
// already defined outside the loop, so a round never reorders interdependent hoists;
// chains resolve over successive rounds.
//
// Load hoisting. A Load of a global or stack slot is hoisted when the location can't
// change across the loop: its base is a GlobalAddr/SlotAddr (not a computed pointer)
// that is never address-taken (so nothing can alias it), the loop contains no
// Call/Prim (a callee could write it), and no Store/Mem* in the loop writes that
// exact base. A global/slot is always a mapped address, so the load never faults —
// hoisting it (even out of a zero-trip loop) is side-effect-free.

package ir

import "sort"

// LICM hoists loop-invariant instructions out of every loop in p, in place.
func LICM(p *Program) {
	for fi := range p.Funcs {
		licmFunc(&p.Funcs[fi])
	}
}

func licmFunc(f *Func) {
	cfg := newCfg(f)
	dom := newDomTree(f, cfg)
	loops := newLoopForest(f, cfg, dom)

	// Snapshot each loop's (hoist target, body), innermost-first, so an outer pass can
	// re-hoist what an inner pass exposed.
	order := make([]int, len(loops.Loops))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		return loops.Depth[loops.Loops[order[a]].Header] > loops.Depth[loops.Loops[order[b]].Header]
	})
	type work struct {
		target BlockId
		body   map[BlockId]struct{}
	}
	var jobs []work
	for _, li := range order {
		l := &loops.Loops[li]
		target := dom.Idom[l.Header]
		// No valid out-of-loop target (header is the function entry): skip this loop.
		if target == blockNone {
			continue
		}
		if _, inLoop := l.Body[target]; inLoop {
			continue
		}
		jobs = append(jobs, work{target: target, body: l.Body})
	}

	// Memory model for load hoisting: which vreg names a global/slot base, and which
	// of those bases ever have their address taken. Stable under hoisting (it moves
	// instructions, never changes dsts/operands), so compute it once.
	mem := newMemInfo(f)
	for _, j := range jobs {
		hoistLoop(f, j.target, j.body, mem)
	}
}

// hoistLoop hoists invariant instructions out of body to the end of target, to a
// fixpoint.
func hoistLoop(f *Func, target BlockId, body map[BlockId]struct{}, mem *memInfo) {
	bodyBlocks := make([]BlockId, 0, len(body))
	for b := range body {
		bodyBlocks = append(bodyBlocks, b)
	}
	// The loop's memory effects, stable across the fixpoint (hoisting only removes
	// loads/pure ops, never adds a Store/Call).
	eff := newLoopEffects(f, bodyBlocks, mem)

	for {
		def := defBlocks(f)
		// A vreg is loop-invariant iff it is not defined inside the loop body.
		invariant := func(v Vreg) bool {
			db := def[v]
			if db == blockNone {
				return true
			}
			_, inLoop := body[db]
			return !inLoop
		}

		var hoisted []Inst
		for _, b := range bodyBlocks {
			blk := &f.Blocks[b]
			kept := make([]Inst, 0, len(blk.Insts))
			for _, inst := range blk.Insts {
				// A pure op or a memory-invariant load, with every operand (the load's
				// address included) already defined outside the loop.
				ok := allUsesInvariant(inst, invariant)
				if ok {
					if ld, isLoad := inst.(*Load); isLoad {
						ok = loadHoistable(ld.Addr, mem, eff)
					} else {
						ok = hoistable(inst)
					}
				}
				if ok {
					hoisted = append(hoisted, inst)
				} else {
					kept = append(kept, inst)
				}
			}
			blk.Insts = kept
		}
		if len(hoisted) == 0 {
			break
		}
		// Append before the target's terminator (its operands all dominate target).
		f.Blocks[target].Insts = append(f.Blocks[target].Insts, hoisted...)
	}
}

// defBlocks is the block defining each vreg: params at the entry, phis and
// instructions at their block. blockNone for a vreg with no definition.
func defBlocks(f *Func) []BlockId {
	def := make([]BlockId, f.NVregs)
	for i := range def {
		def[i] = blockNone
	}
	for _, p := range f.Params {
		def[p.Vreg] = f.Entry
	}
	for bi := range f.Blocks {
		b := &f.Blocks[bi]
		for _, phi := range b.Phis {
			def[phi.Dst] = b.ID
		}
		for _, inst := range b.Insts {
			if d, ok := InstDef(inst); ok {
				def[d] = b.ID
			}
		}
	}
	return def
}

// hoistable reports whether i is a pure, non-trapping instruction LICM may relocate.
func hoistable(i Inst) bool {
	switch x := i.(type) {
	case *Bin:
		// Integer divide/modulo can fault on an invariant zero divisor; hoisting it
		// past a zero-trip loop could introduce a fault. (Float div/mod yield inf/NaN.)
		return !((x.Op == BinDiv || x.Op == BinMod) && !x.Ty.IsFloat())
	case *Un, *Cast, *Cmp, *PtrAdd, *SlotAddr, *GlobalAddr, *StrAddr, *FuncAddr:
		return true
	default:
		return false
	}
}

// allUsesInvariant reports whether every vreg i reads is loop-invariant.
func allUsesInvariant(i Inst, invariant func(Vreg) bool) bool {
	ok := true
	instUses(i, func(r Vreg) {
		if !invariant(r) {
			ok = false
		}
	})
	return ok
}

// memBase is a disjoint memory base — a named global or stack slot. Two different
// bases never alias; a computed pointer is not a base.
type memBase struct {
	isSlot bool
	id     uint32
}

// memInfo holds whole-function memory facts for load hoisting.
type memInfo struct {
	// base maps each vreg that is exactly a GlobalAddr/SlotAddr to its base.
	base map[Vreg]memBase
	// taken is the set of bases whose address is taken (flows somewhere other than a
	// direct memory-access operand), so a pointer could alias them.
	taken map[memBase]struct{}
}

func newMemInfo(f *Func) *memInfo {
	base := map[Vreg]memBase{}
	for bi := range f.Blocks {
		for _, i := range f.Blocks[bi].Insts {
			switch x := i.(type) {
			case *GlobalAddr:
				base[x.Dst] = memBase{isSlot: false, id: x.Global}
			case *SlotAddr:
				base[x.Dst] = memBase{isSlot: true, id: x.Slot}
			}
		}
	}
	taken := map[memBase]struct{}{}
	mark := func(v Vreg) {
		if mb, ok := base[v]; ok {
			taken[mb] = struct{}{}
		}
	}
	// The addr of a Load/Store and a Mem* location operand access memory in place —
	// not an escape. Every other operand use takes the address, so it escapes.
	for bi := range f.Blocks {
		b := &f.Blocks[bi]
		for _, i := range b.Insts {
			switch x := i.(type) {
			case *Load, *MemZero, *MemCpy:
				// in-place memory accesses: no operand escapes
			case *Store:
				if x.Val.Kind == ValReg {
					mark(x.Val.Reg)
				}
			default:
				instUses(i, mark)
			}
		}
		termUses(b.Term, mark)
	}
	return &memInfo{base: base, taken: taken}
}

// addrBase is the disjoint base a Load/Store address denotes, or false for a
// computed pointer.
func (m *memInfo) addrBase(addr Val) (memBase, bool) {
	if r, ok := addr.AsReg(); ok {
		if mb, ok := m.base[r]; ok {
			return mb, true
		}
	}
	return memBase{}, false
}

// loopEffects is a loop's memory writes, used to decide which loads stay invariant.
type loopEffects struct {
	// hasCall: the loop contains a call — a callee may write any global.
	hasCall bool
	// written: the exact bases the loop writes via a direct Store/Mem*.
	written map[memBase]struct{}
}

func newLoopEffects(f *Func, body []BlockId, mem *memInfo) *loopEffects {
	eff := &loopEffects{written: map[memBase]struct{}{}}
	for _, b := range body {
		for _, i := range f.Blocks[b].Insts {
			switch x := i.(type) {
			case *Call, *PrimInst:
				eff.hasCall = true
			case *Store:
				if mb, ok := mem.addrBase(x.Addr); ok {
					eff.written[mb] = struct{}{}
				}
			case *MemZero:
				if mb, ok := mem.addrBase(x.Dst); ok {
					eff.written[mb] = struct{}{}
				}
			case *MemCpy:
				if mb, ok := mem.addrBase(x.Dst); ok {
					eff.written[mb] = struct{}{}
				}
			}
		}
	}
	return eff
}

// loadHoistable reports whether a Load from addr is invariant across the loop: a
// disjoint, never-address-taken base, no call in the loop, and no store in the loop
// to that exact base.
func loadHoistable(addr Val, mem *memInfo, eff *loopEffects) bool {
	if eff.hasCall {
		return false
	}
	mb, ok := mem.addrBase(addr)
	if !ok {
		return false
	}
	_, aliased := mem.taken[mb]
	_, written := eff.written[mb]
	return !aliased && !written
}

// instUses visits each vreg an instruction reads.
func instUses(i Inst, f func(Vreg)) {
	InstForEachUse(i, func(v Val) {
		if r, ok := v.AsReg(); ok {
			f(r)
		}
	})
}

// termUses visits each vreg a terminator reads.
func termUses(t Term, f func(Vreg)) {
	TermForEachUse(t, func(v Val) {
		if r, ok := v.AsReg(); ok {
			f(r)
		}
	})
}
