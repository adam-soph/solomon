// Function inlining on the SSA IR, run by Lower; the interpreter and the native
// backends consume the same optimized IR. A small, non-recursive callee called directly is
// spliced into its caller: the call site's block is split, the callee's blocks are
// cloned in (with vregs / slots / block ids offset into the caller's space), each
// callee Ret becomes a branch to the continuation, and the call's result becomes a
// phi over the returned values. Eliminating the call exposes the callee's body to
// the caller's later optimizations.
//
// Strictly scoped for safety: direct calls only; a defined, non-varargs,
// non-recursive callee with a scalar/void return (no sret aggregate) and no
// exception regions; bounded size; and a per-caller budget so inlining always
// terminates. Verify re-checks each result.
//
// Callee bodies are deep-cloned explicitly (see clone* below): copying a []Inst
// aliases the instruction structs, so shifting them would corrupt the shared
// snapshot.

package ir

// maxCalleeInsts is the largest callee (instruction count) to inline;
// maxInlinesPerFunc bounds the inlines applied to one caller.
const (
	maxCalleeInsts    = 40
	maxInlinesPerFunc = 16
)

// Inline splices small, non-recursive direct callees into their callers, in place.
func Inline(p *Program) {
	// Snapshot the inlinable callee bodies up front (deep-cloned), so a caller can be
	// mutated while a callee is read, and so inlining always uses the original body
	// rather than one that has itself been inlined into.
	var callees []Func
	for i := range p.Funcs {
		if inlinableCallee(&p.Funcs[i]) {
			callees = append(callees, cloneFunc(&p.Funcs[i]))
		}
	}
	if len(callees) == 0 {
		return
	}
	for ci := range p.Funcs {
		caller := &p.Funcs[ci]
		for applied := 0; applied < maxInlinesPerFunc; applied++ {
			st, ok := findCallSite(caller, callees)
			if !ok {
				break
			}
			var callee *Func
			for k := range callees {
				if callees[k].Name == st.callee {
					callee = &callees[k]
					break
				}
			}
			inlineOne(caller, callee, st.block, st.inst)
		}
	}
}

// inlinableCallee reports whether f is inlinable: defined (has blocks), not varargs,
// returns void or a scalar (no sret aggregate), an entry block with no phis, no
// exception regions, no loop, and not too large.
//
// The loop exclusion is a register-pressure guard: inlining a loop-bearing helper
// into a caller that is itself in a loop lengthens both loops' live ranges.
func inlinableCallee(f *Func) bool {
	if len(f.Blocks) == 0 || f.Varargs || f.Ret.Kind == RetAgg {
		return false
	}
	if len(f.Blocks[f.Entry].Phis) > 0 {
		return false
	}
	insts := 0
	for bi := range f.Blocks {
		for _, i := range f.Blocks[bi].Insts {
			insts++
			switch i.(type) {
			case *TryBegin, *TryEnd:
				return false
			}
		}
	}
	if insts > maxCalleeInsts || hasLoop(f) {
		return false
	}
	return true
}

// hasLoop reports whether f's CFG contains a back-edge (a successor that dominates
// its source).
func hasLoop(f *Func) bool {
	cfg := newCfg(f)
	dom := newDomTree(f, cfg)
	for u := range cfg.Succs {
		for _, v := range cfg.Succs[u] {
			if dom.dominates(v, BlockId(u)) {
				return true
			}
		}
	}
	return false
}

type site struct {
	block  int
	inst   int
	callee string
}

// findCallSite is the first inlinable direct call in caller: a Call to a known
// inlinable callee (not the caller itself — no direct recursion), with no sret and
// a variadic-free, scalar/void shape.
func findCallSite(caller *Func, callees []Func) (site, bool) {
	for bi := range caller.Blocks {
		b := &caller.Blocks[bi]
		for ii, inst := range b.Insts {
			call, ok := inst.(*Call)
			if !ok || call.Callee.Kind != CalleeDirect || call.Sret != nil {
				continue
			}
			name := call.Callee.Name
			if call.Varargs.IsVarargs || name == caller.Name || call.Ret.Kind == RetAgg {
				continue
			}
			for k := range callees {
				if callees[k].Name == name {
					return site{block: bi, inst: ii, callee: name}, true
				}
			}
		}
	}
	return site{}, false
}

// shiftInst adds voff to every vreg (def + operands) and soff to every slot id.
func shiftInst(inst Inst, voff, soff uint32) {
	if d := InstDefMut(inst); d != nil {
		*d += voff
	}
	InstForEachUseMut(inst, func(v *Val) {
		if v.Kind == ValReg {
			v.Reg += voff
		}
	})
	if s, ok := inst.(*SlotAddr); ok {
		s.Slot += soff
	}
}

// shiftTermBlocks adds boff to every block id a terminator targets.
func shiftTermBlocks(term Term, boff BlockId) {
	switch t := term.(type) {
	case *Br:
		t.Target += boff
	case *CondBr:
		t.T += boff
		t.F += boff
	case *Switch:
		for i := range t.Cases {
			t.Cases[i].Block += boff
		}
		t.Default += boff
	}
}

// inlineOne splices callee into caller at caller.Blocks[bi].Insts[ci] (the call).
func inlineOne(caller *Func, callee *Func, bi, ci int) {
	voff := caller.NVregs
	soff := uint32(len(caller.Slots))
	contID := BlockId(len(caller.Blocks))
	cloneOff := contID + 1 // callee block ids are shifted past cont
	entryClone := callee.Entry + cloneOff

	// Pull the call apart.
	call := caller.Blocks[bi].Insts[ci].(*Call)
	dst := call.Dst
	args := call.Args

	// Split the call block: tail (insts after the call) + original terminator move to
	// cont. Capture the tail before truncating, then drop the call itself.
	cb := &caller.Blocks[bi]
	tail := append([]Inst(nil), cb.Insts[ci+1:]...)
	cb.Insts = cb.Insts[:ci]
	origTerm := cb.Term
	cb.Term = &Br{Target: entryClone}

	// Bind params: param_clone = arg at the end of the call block, before the branch.
	for k := 0; k < len(callee.Params) && k < len(args); k++ {
		p := callee.Params[k]
		cb.Insts = append(cb.Insts, &Mov{Dst: p.Vreg + voff, Ty: argIRTy(p.Ty), Src: args[k].Val})
	}

	// Clone the callee blocks, offsetting ids/vregs/slots, turning each Ret into a
	// branch to cont and collecting the returned values for the result phi.
	var retArgs []PhiArg
	cloned := make([]Block, 0, len(callee.Blocks))
	for _, ccb := range callee.Blocks {
		newID := ccb.ID + cloneOff
		phis := make([]Phi, len(ccb.Phis))
		for j, ph := range ccb.Phis {
			np := clonePhi(ph)
			np.Dst += voff
			for ai := range np.Args {
				np.Args[ai].Pred += cloneOff
				if np.Args[ai].Val.Kind == ValReg {
					np.Args[ai].Val.Reg += voff
				}
			}
			phis[j] = np
		}
		insts := make([]Inst, len(ccb.Insts))
		for j, in := range ccb.Insts {
			ni := cloneInst(in)
			shiftInst(ni, voff, soff)
			insts[j] = ni
		}
		var term Term
		if rt, ok := ccb.Term.(*RetTerm); ok {
			if rt.Val != nil {
				rv := *rt.Val
				if rv.Kind == ValReg {
					rv.Reg += voff
				}
				retArgs = append(retArgs, PhiArg{Pred: newID, Val: rv})
			}
			term = &Br{Target: contID}
		} else {
			t := cloneTerm(ccb.Term)
			// Offset both the vreg operands and the target block ids.
			TermForEachUseMut(t, func(v *Val) {
				if v.Kind == ValReg {
					v.Reg += voff
				}
			})
			shiftTermBlocks(t, cloneOff)
			term = t
		}
		cloned = append(cloned, Block{ID: newID, Phis: phis, Insts: insts, Term: term})
	}

	// Build the continuation block: result phi (if the call had a dst), then the tail
	// + original terminator.
	cont := Block{ID: contID, Insts: tail, Term: origTerm}
	if dst != nil {
		ty := TyI64
		if callee.Ret.Kind == RetScalar {
			ty = callee.Ret.Ty
		}
		cont.Phis = append(cont.Phis, Phi{Dst: *dst, Ty: ty, Args: retArgs})
	}

	// Any block the call block originally branched to now has cont as its predecessor,
	// not bi — fix up their phi predecessor ids.
	for _, succ := range TermSuccessors(cont.Term) {
		sb := &caller.Blocks[succ]
		for pi := range sb.Phis {
			for ai := range sb.Phis[pi].Args {
				if sb.Phis[pi].Args[ai].Pred == BlockId(bi) {
					sb.Phis[pi].Args[ai].Pred = contID
				}
			}
		}
	}

	caller.Blocks = append(caller.Blocks, cont)
	caller.Blocks = append(caller.Blocks, cloned...)
	caller.Slots = append(caller.Slots, callee.Slots...)
	caller.NVregs += callee.NVregs
}

// argIRTy is the Ty to carry a parameter binding Mov.
func argIRTy(ty ArgTy) Ty {
	switch ty.Kind {
	case ArgTyInt:
		return ty.Ty
	case ArgTyFloat:
		return TyF64
	default: // ArgTyAggAddr
		return TyPtr
	}
}

// ---- IR deep-clone ----

// cloneInst returns an independent deep copy of inst, so it can be offset without
// disturbing the shared snapshot it came from.
func cloneInst(inst Inst) Inst {
	switch x := inst.(type) {
	case *Bin:
		c := *x
		return &c
	case *Un:
		c := *x
		return &c
	case *Cast:
		c := *x
		return &c
	case *Cmp:
		c := *x
		return &c
	case *Mov:
		c := *x
		return &c
	case *SlotAddr:
		c := *x
		return &c
	case *GlobalAddr:
		c := *x
		return &c
	case *StrAddr:
		c := *x
		return &c
	case *FuncAddr:
		c := *x
		return &c
	case *PtrAdd:
		c := *x
		return &c
	case *Load:
		c := *x
		return &c
	case *Store:
		c := *x
		return &c
	case *MemCpy:
		c := *x
		return &c
	case *MemZero:
		c := *x
		return &c
	case *Call:
		c := *x
		if x.Dst != nil {
			d := *x.Dst
			c.Dst = &d
		}
		c.Args = append([]ArgVal(nil), x.Args...)
		if x.Sret != nil {
			s := *x.Sret
			c.Sret = &s
		}
		if x.Varargs.Buf != nil {
			vb := *x.Varargs.Buf
			c.Varargs.Buf = &vb
		}
		return &c
	case *PrimInst:
		c := *x
		if x.Dst != nil {
			d := *x.Dst
			c.Dst = &d
		}
		c.Args = append([]Val(nil), x.Args...)
		if x.Width != nil {
			w := *x.Width
			c.Width = &w
		}
		return &c
	case *TryBegin:
		c := *x
		return &c
	case *TryEnd:
		c := *x
		return &c
	default:
		return inst
	}
}

// cloneTerm returns an independent deep copy of term.
func cloneTerm(term Term) Term {
	switch x := term.(type) {
	case *Br:
		c := *x
		return &c
	case *CondBr:
		c := *x
		return &c
	case *Switch:
		c := *x
		c.Cases = append([]SwitchCase(nil), x.Cases...)
		return &c
	case *RetTerm:
		c := *x
		if x.Val != nil {
			v := *x.Val
			c.Val = &v
		}
		return &c
	case *Throw:
		c := *x
		return &c
	case *Rethrow:
		c := *x
		return &c
	case *Unreachable:
		c := *x
		return &c
	default:
		return term
	}
}

// clonePhi returns a copy of p with an independent Args slice.
func clonePhi(p Phi) Phi {
	p.Args = append([]PhiArg(nil), p.Args...)
	return p
}

// cloneFunc returns an independent deep copy of f.
func cloneFunc(f *Func) Func {
	c := *f
	c.Params = append([]Param(nil), f.Params...)
	c.Slots = append([]SlotInfo(nil), f.Slots...)
	c.Blocks = make([]Block, len(f.Blocks))
	for i := range f.Blocks {
		b := &f.Blocks[i]
		nb := Block{ID: b.ID, Term: cloneTerm(b.Term)}
		nb.Phis = make([]Phi, len(b.Phis))
		for j, ph := range b.Phis {
			nb.Phis[j] = clonePhi(ph)
		}
		nb.Insts = make([]Inst, len(b.Insts))
		for j, in := range b.Insts {
			nb.Insts[j] = cloneInst(in)
		}
		c.Blocks[i] = nb
	}
	return c
}
