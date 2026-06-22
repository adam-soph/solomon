package ir

import "fmt"

// Verify runs structural sanity checks over a Program: every block/slot/string/
// global reference is in range, blocks are singly terminated, every Vreg is defined
// at most once (SSA) and every used vreg is defined somewhere, and each phi has one
// argument per predecessor block. Returns the list of problems found (empty => OK).
//
// This is a cheap guard, not a full dominance verifier.
func Verify(p *Program) []string {
	var errs []string
	for i := range p.Funcs {
		verifyFunc(&p.Funcs[i], p, &errs)
	}
	return errs
}

func verifyFunc(f *Func, p *Program, errs *[]string) {
	nblocks := uint32(len(f.Blocks))
	here := func(what string) string { return fmt.Sprintf("fn %s: %s", f.Name, what) }

	if f.Entry >= nblocks {
		*errs = append(*errs, here(fmt.Sprintf("entry block %d out of range", f.Entry)))
	}
	for i := range f.Blocks {
		if f.Blocks[i].ID != BlockId(i) {
			*errs = append(*errs, here(fmt.Sprintf("block %d has mismatched id %d", i, f.Blocks[i].ID)))
		}
	}

	// Predecessor map, derived from terminators.
	preds := make([][]BlockId, len(f.Blocks))
	for bi := range f.Blocks {
		b := &f.Blocks[bi]
		for _, s := range TermSuccessors(b.Term) {
			if s < nblocks {
				preds[s] = append(preds[s], b.ID)
			} else {
				*errs = append(*errs, here(fmt.Sprintf("block %d branches to invalid block %d", b.ID, s)))
			}
		}
	}

	// SSA: collect definitions, check single-assignment.
	defined := make([]bool, f.NVregs)
	defVreg := func(v Vreg) {
		switch {
		case v >= f.NVregs:
			*errs = append(*errs, fmt.Sprintf("fn %s: vreg %%%d >= n_vregs %d", f.Name, v, f.NVregs))
		case defined[v]:
			*errs = append(*errs, fmt.Sprintf("fn %s: vreg %%%d defined more than once", f.Name, v))
		default:
			defined[v] = true
		}
	}
	for _, prm := range f.Params {
		defVreg(prm.Vreg)
	}
	for bi := range f.Blocks {
		b := &f.Blocks[bi]
		for _, phi := range b.Phis {
			defVreg(phi.Dst)
		}
		for _, inst := range b.Insts {
			if d, ok := InstDef(inst); ok {
				defVreg(d)
			}
		}
	}

	// Every used vreg must be defined somewhere; check block/slot/global/string refs.
	useReg := func(v Vreg) {
		if v >= f.NVregs || !defined[v] {
			*errs = append(*errs, fmt.Sprintf("fn %s: use of undefined vreg %%%d", f.Name, v))
		}
	}
	useVal := func(val Val) {
		if v, ok := val.AsReg(); ok {
			useReg(v)
		}
	}
	for bi := range f.Blocks {
		b := &f.Blocks[bi]
		pset := preds[b.ID]
		for _, phi := range b.Phis {
			if len(phi.Args) != len(pset) {
				*errs = append(*errs, here(fmt.Sprintf("block %d: phi %%%d has %d args but %d predecessors",
					b.ID, phi.Dst, len(phi.Args), len(pset))))
			}
			for _, pa := range phi.Args {
				if !containsBlock(pset, pa.Pred) {
					*errs = append(*errs, here(fmt.Sprintf("block %d: phi %%%d names non-predecessor block %d",
						b.ID, phi.Dst, pa.Pred)))
				}
				useVal(pa.Val)
			}
		}
		for _, inst := range b.Insts {
			InstForEachUse(inst, useVal)
			instCheckRefs(inst, f, p, errs)
		}
		TermForEachUse(b.Term, useVal)
	}
}

func containsBlock(s []BlockId, b BlockId) bool {
	for _, x := range s {
		if x == b {
			return true
		}
	}
	return false
}

// instCheckRefs range-checks the non-operand ids an instruction names (slot/global/
// string indices, the TryBegin pad block and frame slot). Operand Val uses are
// checked separately via InstForEachUse.
func instCheckRefs(inst Inst, f *Func, p *Program, errs *[]string) {
	nslots := uint32(len(f.Slots))
	switch i := inst.(type) {
	case *SlotAddr:
		if i.Slot >= nslots {
			*errs = append(*errs, fmt.Sprintf("fn %s: SlotAddr of invalid slot %d", f.Name, i.Slot))
		}
	case *GlobalAddr:
		if int(i.Global) >= len(p.Globals) {
			*errs = append(*errs, fmt.Sprintf("fn %s: GlobalAddr of invalid global %d", f.Name, i.Global))
		}
	case *StrAddr:
		if int(i.Str) >= len(p.Strings) {
			*errs = append(*errs, fmt.Sprintf("fn %s: StrAddr of invalid string %d", f.Name, i.Str))
		}
	case *TryBegin:
		if i.Pad >= uint32(len(f.Blocks)) {
			*errs = append(*errs, fmt.Sprintf("fn %s: TryBegin to invalid pad block %d", f.Name, i.Pad))
		}
		if i.Frame >= nslots {
			*errs = append(*errs, fmt.Sprintf("fn %s: TryBegin with invalid frame slot %d", f.Name, i.Frame))
		}
	}
}
