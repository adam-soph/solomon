// Dead-code elimination on the SSA IR: a mark-sweep over pure values. An
// instruction with side effects is a root and is always kept; a pure instruction
// (or a phi) is kept only if its result is transitively reached from a root or a
// terminator. The mark-sweep — rather than a use-count fixpoint — also collects
// dead phi cycles: two mutually-referencing phis that nothing else uses are never
// reached from a root, so both are swept.
//
// Load is treated as a root (kept even if its result is unused): a load through a
// computed pointer could fault, and DCE has no aliasing proof that the address is
// mapped. CSE removes the loads it can prove redundant; DCE only removes pure
// register computation.

package ir

import "slices"

// DCE runs dead-code elimination over every function in p.
func DCE(p *Program) {
	for i := range p.Funcs {
		dceFunc(&p.Funcs[i])
	}
}

// isPure reports whether an instruction may be removed when its result is unused.
// Effectful instructions (Load, Store, MemCpy, MemZero, Call, PrimInst, TryBegin,
// TryEnd) are roots and always kept.
func isPure(i Inst) bool {
	switch i.(type) {
	case *Bin, *Un, *Cmp, *Cast, *Mov, *PtrAdd, *SlotAddr, *GlobalAddr, *StrAddr, *FuncAddr:
		return true
	default:
		return false
	}
}

// dceDef records where a vreg is defined, so marking a value live can mark its
// defining site's operands live in turn.
type dceDef struct {
	block BlockId
	idx   int
	phi   bool // true: Blocks[block].Phis[idx]; false: Blocks[block].Insts[idx]
	ok    bool
}

func dceFunc(f *Func) {
	n := int(f.NVregs)
	if n == 0 {
		return
	}

	defOf := make([]dceDef, n)
	for bi := range f.Blocks {
		b := &f.Blocks[bi]
		for pi := range b.Phis {
			defOf[b.Phis[pi].Dst] = dceDef{block: BlockId(bi), idx: pi, phi: true, ok: true}
		}
		for ii, inst := range b.Insts {
			if d, ok := InstDef(inst); ok {
				defOf[d] = dceDef{block: BlockId(bi), idx: ii, ok: true}
			}
		}
	}

	live := make([]bool, n)
	var work []Vreg
	mark := func(v Vreg) {
		if !live[v] {
			live[v] = true
			work = append(work, v)
		}
	}
	markVal := func(v Val) {
		if r, ok := v.AsReg(); ok {
			mark(r)
		}
	}

	// Roots: the operands of every effectful instruction and every terminator.
	for bi := range f.Blocks {
		b := &f.Blocks[bi]
		for _, inst := range b.Insts {
			if !isPure(inst) {
				InstForEachUse(inst, markVal)
			}
		}
		TermForEachUse(b.Term, markVal)
	}

	// Propagate liveness backward through pure defs and phis.
	for len(work) > 0 {
		v := work[len(work)-1]
		work = work[:len(work)-1]
		d := defOf[v]
		if !d.ok {
			continue
		}
		if d.phi {
			for _, a := range f.Blocks[d.block].Phis[d.idx].Args {
				markVal(a.Val)
			}
		} else {
			InstForEachUse(f.Blocks[d.block].Insts[d.idx], markVal)
		}
	}

	// Sweep: drop dead phis and dead pure instructions; keep everything effectful.
	for bi := range f.Blocks {
		b := &f.Blocks[bi]
		b.Phis = slices.DeleteFunc(b.Phis, func(phi Phi) bool { return !live[phi.Dst] })
		b.Insts = slices.DeleteFunc(b.Insts, func(inst Inst) bool {
			d, ok := InstDef(inst)
			return ok && isPure(inst) && !live[d]
		})
	}
}
