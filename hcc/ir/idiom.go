// Loop-idiom recognition on the SSA IR, run by Lower; the interpreter and the native
// backends consume the same optimized IR. Currently one idiom:
// Kernighan's population count, `while (x) { x = x & (x - 1); c = c + 1; }`, which
// clears the lowest set bit each iteration and so runs popcount(x0) times. The whole
// loop is replaced by a constant-time bit-twiddling popcount of the initial value,
// computed in the preheader, with the running count forwarded to the exit.
//
// The popcount is emitted as a single UnPopcount op the backends lower optimally
// (arm64 cnt; x86 expands it to the SWAR sequence in ExpandPopcount). The matcher is
// deliberately strict (exact instruction shape, operand wiring, and x dead past the
// loop), so it fires only on the genuine idiom; any near-miss is left alone.

package ir

// RecognizeIdioms rewrites recognized loop idioms in every function of p, in place.
func RecognizeIdioms(p *Program) {
	for fi := range p.Funcs {
		idiomRunFunc(&p.Funcs[fi])
	}
}

// ExpandPopcount expands every UnPopcount into the portable SWAR Bin sequence, for
// backends with no population-count instruction (x86). It is a per-backend lowering,
// not part of the shared Lower pipeline: the interpreter and the arm64 backend
// consume UnPopcount directly (arm64 lowers it to cnt), so they simply do not run it.
//
// It mutates p in place (rather than producing a fresh program): the IR has no
// deep-clone yet, and only the x86 backend — operating at its own lowering boundary —
// runs this pass.
func ExpandPopcount(p *Program) {
	for fi := range p.Funcs {
		f := &p.Funcs[fi]
		next := f.NVregs
		for bi := range f.Blocks {
			b := &f.Blocks[bi]
			newInsts := make([]Inst, 0, len(b.Insts))
			for _, inst := range b.Insts {
				if un, ok := inst.(*Un); ok && un.Op == UnPopcount {
					r := EmitPopcount(&newInsts, &next, un.Src)
					newInsts = append(newInsts, &Mov{Dst: un.Dst, Ty: TyI64, Src: r})
				} else {
					newInsts = append(newInsts, inst)
				}
			}
			b.Insts = newInsts
		}
		f.NVregs = next
	}
}

// phiArgFrom is the value a phi carries from a given predecessor block, if present.
func phiArgFrom(phi *Phi, block BlockId) (Val, bool) {
	for _, a := range phi.Args {
		if a.Pred == block {
			return a.Val, true
		}
	}
	return Val{}, false
}

// phiArgNotFrom is the sole (predecessor, value) of a phi whose predecessor is not
// block, if there is exactly one such arg.
func phiArgNotFrom(phi *Phi, block BlockId) (BlockId, Val, bool) {
	var found PhiArg
	n := 0
	for _, a := range phi.Args {
		if a.Pred != block {
			found = a
			n++
		}
	}
	if n == 1 {
		return found.Pred, found.Val, true
	}
	return 0, Val{}, false
}

// EmitPopcount appends the SWAR 64-bit population count of x to insts, allocating
// fresh vregs from next, and returns the vreg holding the count. All ops are
// wrapping I64 integer ops the backends already support; shifts are logical (count
// every bit regardless of sign).
func EmitPopcount(insts *[]Inst, next *Vreg, x Val) Val {
	const (
		m1  int64 = 0x5555555555555555
		m2  int64 = 0x3333333333333333
		m4  int64 = 0x0f0f0f0f0f0f0f0f
		h01 int64 = 0x0101010101010101
	)
	fresh := func() Vreg {
		v := *next
		*next++
		return v
	}
	bin := func(dst Vreg, op BinOp, lhs, rhs Val) *Bin {
		return &Bin{Dst: dst, Op: op, Ty: TyI64, Signed: false, Lhs: lhs, Rhs: rhs}
	}
	// v = x - ((x >> 1) & M1)
	s1, a1, v1 := fresh(), fresh(), fresh()
	*insts = append(*insts, bin(s1, BinShr, x, ImmIntVal(1)))
	*insts = append(*insts, bin(a1, BinBitAnd, RegVal(s1), ImmIntVal(m1)))
	*insts = append(*insts, bin(v1, BinSub, x, RegVal(a1)))
	// v = (v & M2) + ((v >> 2) & M2)
	lo, s2, hi, v2 := fresh(), fresh(), fresh(), fresh()
	*insts = append(*insts, bin(lo, BinBitAnd, RegVal(v1), ImmIntVal(m2)))
	*insts = append(*insts, bin(s2, BinShr, RegVal(v1), ImmIntVal(2)))
	*insts = append(*insts, bin(hi, BinBitAnd, RegVal(s2), ImmIntVal(m2)))
	*insts = append(*insts, bin(v2, BinAdd, RegVal(lo), RegVal(hi)))
	// v = (v + (v >> 4)) & M4
	s4, sum, v3 := fresh(), fresh(), fresh()
	*insts = append(*insts, bin(s4, BinShr, RegVal(v2), ImmIntVal(4)))
	*insts = append(*insts, bin(sum, BinAdd, RegVal(v2), RegVal(s4)))
	*insts = append(*insts, bin(v3, BinBitAnd, RegVal(sum), ImmIntVal(m4)))
	// count = (v * H01) >> 56
	mul, count := fresh(), fresh()
	*insts = append(*insts, bin(mul, BinMul, RegVal(v3), ImmIntVal(h01)))
	*insts = append(*insts, bin(count, BinShr, RegVal(mul), ImmIntVal(56)))
	return RegVal(count)
}

// instReads reports whether v is read by inst (operand equality on Reg(v)).
func instReads(inst Inst, v Vreg) bool {
	found := false
	InstForEachUse(inst, func(u Val) {
		if u == RegVal(v) {
			found = true
		}
	})
	return found
}

// termReads reports whether v is read by term.
func termReads(term Term, v Vreg) bool {
	found := false
	TermForEachUse(term, func(u Val) {
		if u == RegVal(v) {
			found = true
		}
	})
	return found
}

func idiomRunFunc(f *Func) {
	if len(f.Blocks) < 3 {
		return
	}
	cfg := newCfg(f)
	dom := newDomTree(f, cfg)
	loops := newLoopForest(f, cfg, dom)

	// Collect rewrites first (the match only reads f), then apply them.
	type rewrite struct {
		header, exit, preheader BlockId
		x0, c0                  Val
		phiCDst                 Vreg
	}
	var rewrites []rewrite

	for li := range loops.Loops {
		lp := &loops.Loops[li]
		// A single-block-body loop: one latch, body = {header, latch}.
		if len(lp.Latches) != 1 {
			continue
		}
		body := lp.Latches[0]
		header := lp.Header
		if body == header || len(lp.Body) != 2 {
			continue
		}
		if _, ok := lp.Body[body]; !ok {
			continue
		}
		hblk := &f.Blocks[header]
		// Header: exactly two phis and a CondBr(NonZero x) -> body, exit.
		if len(hblk.Insts) != 0 || len(hblk.Phis) != 2 {
			continue
		}
		cb, ok := hblk.Term.(*CondBr)
		if !ok || cb.Cond.Kind != CondNonZero || cb.Cond.Val.Kind != ValReg {
			continue
		}
		xv := cb.Cond.Val.Reg
		// The true edge must enter the body; the false edge is the exit.
		if cb.T != body {
			continue
		}
		exit := cb.F
		// Identify the x-phi (the loop condition) and the c-phi (the other).
		var phiX, phiC *Phi
		switch {
		case hblk.Phis[0].Dst == xv:
			phiX, phiC = &hblk.Phis[0], &hblk.Phis[1]
		case hblk.Phis[1].Dst == xv:
			phiX, phiC = &hblk.Phis[1], &hblk.Phis[0]
		default:
			continue
		}
		// Body must be exactly: t = x - 1; x_next = x & t; c_next = c + 1; Br header.
		bblk := &f.Blocks[body]
		if len(bblk.Phis) != 0 || len(bblk.Insts) != 3 {
			continue
		}
		if br, ok := bblk.Term.(*Br); !ok || br.Target != header {
			continue
		}
		x := phiX.Dst
		c := phiC.Dst
		// inst 0: t = x - 1
		i0, ok := bblk.Insts[0].(*Bin)
		if !ok || i0.Op != BinSub || i0.Lhs.Kind != ValReg || i0.Rhs.Kind != ValImmInt || i0.Rhs.Int != 1 {
			continue
		}
		tdst := i0.Dst
		if i0.Lhs.Reg != x {
			continue
		}
		// inst 1: x_next = x & t  (either operand order)
		i1, ok := bblk.Insts[1].(*Bin)
		if !ok || i1.Op != BinBitAnd || i1.Lhs.Kind != ValReg || i1.Rhs.Kind != ValReg {
			continue
		}
		xn := i1.Dst
		al, ar := i1.Lhs.Reg, i1.Rhs.Reg
		if !((al == x && ar == tdst) || (al == tdst && ar == x)) {
			continue
		}
		// inst 2: c_next = c + 1  (either operand order)
		i2, ok := bblk.Insts[2].(*Bin)
		if !ok || i2.Op != BinAdd {
			continue
		}
		cn := i2.Dst
		cnOK := (i2.Lhs.Kind == ValReg && i2.Lhs.Reg == c && i2.Rhs.Kind == ValImmInt && i2.Rhs.Int == 1) ||
			(i2.Rhs.Kind == ValReg && i2.Rhs.Reg == c && i2.Lhs.Kind == ValImmInt && i2.Lhs.Int == 1)
		if !cnOK {
			continue
		}
		// The phis must take x_next / c_next from the body, and a preheader value from
		// the other (sole) predecessor.
		if v, ok := phiArgFrom(phiX, body); !ok || v != RegVal(xn) {
			continue
		}
		if v, ok := phiArgFrom(phiC, body); !ok || v != RegVal(cn) {
			continue
		}
		preX, x0, okx := phiArgNotFrom(phiX, body)
		preC, c0, okc := phiArgNotFrom(phiC, body)
		if !okx || !okc || preX != preC {
			continue
		}
		preheader := preX
		// x must be dead past the loop: used only by the header's CondBr and the body.
		xEscapes := false
		for bi := range f.Blocks {
			blk := &f.Blocks[bi]
			inBody := BlockId(bi) == body
			inHeader := BlockId(bi) == header
			for pi := range blk.Phis {
				p := &blk.Phis[pi]
				if p.Dst != x {
					for _, a := range p.Args {
						if a.Val == RegVal(x) {
							xEscapes = true
						}
					}
				}
			}
			if !inBody {
				for _, in := range blk.Insts {
					if instReads(in, x) {
						xEscapes = true
					}
				}
			}
			if !inHeader && termReads(blk.Term, x) {
				xEscapes = true
			}
			if xEscapes {
				break
			}
		}
		if xEscapes {
			continue
		}

		rewrites = append(rewrites, rewrite{
			header:    header,
			exit:      exit,
			preheader: preheader,
			x0:        x0,
			c0:        c0,
			phiCDst:   c,
		})
	}

	if len(rewrites) == 0 {
		return
	}
	next := f.NVregs
	for _, rw := range rewrites {
		// Preheader: pc = popcount(x0), then forward c0 + pc. simplify already ran, so
		// fold c0+pc here: when c0 is 0 (a counter starting at 0 — the usual case)
		// forward pc directly rather than emitting a dead 0 + pc add.
		pc := next
		next++
		tail := []Inst{&Un{Dst: pc, Op: UnPopcount, Ty: TyI64, Src: rw.x0}}
		var forwarded Val
		if rw.c0 == ImmIntVal(0) {
			forwarded = RegVal(pc)
		} else {
			cFinal := next
			next++
			tail = append(tail, &Bin{Dst: cFinal, Op: BinAdd, Ty: TyI64, Signed: true, Lhs: rw.c0, Rhs: RegVal(pc)})
			forwarded = RegVal(cFinal)
		}
		f.Blocks[rw.preheader].Insts = append(f.Blocks[rw.preheader].Insts, tail...)
		// Forward the final count into the c-phi's preheader arg, and bypass the loop.
		hblk := &f.Blocks[rw.header]
		for pi := range hblk.Phis {
			if hblk.Phis[pi].Dst != rw.phiCDst {
				continue
			}
			for ai := range hblk.Phis[pi].Args {
				if hblk.Phis[pi].Args[ai].Pred == rw.preheader {
					hblk.Phis[pi].Args[ai].Val = forwarded
				}
			}
		}
		f.Blocks[rw.header].Term = &Br{Target: rw.exit}
	}
	f.NVregs = next
}
