// Induction-variable strength reduction: an IR→IR pass run after LICM.
//
// A basic induction variable k = phi(k0, k + c) (a header phi whose latch value is
// the variable plus a constant step c) that feeds a PtrAdd(base, k, stride) with a
// loop-invariant base and constant stride recomputes base + k*stride every
// iteration — a multiply by stride. This rewrites it to a parallel induction
// variable q = phi(base + k0*stride, q + c*stride), turning the multiply into a
// single add on the back-edge; q is then exactly the running pointer (e.g. matmul's
// &b[k][0] advancing one row per step). It is semantics-preserving:
// (k0 + n*c)*stride == k0*stride + n*(c*stride) under the IR's wrapping two's-
// complement arithmetic, so q == base + k*stride at every iteration.
//
// Conservative shape only: a natural loop with one latch whose header's
// predecessors are exactly the preheader (the header's immediate dominator, where
// q0 is computed) and that latch (where q's step is computed). Anything else is
// skipped.

package ir

import "slices"

// IVSR runs induction-variable strength reduction over every function in p.
func IVSR(p *Program) {
	for i := range p.Funcs {
		ivsrFunc(&p.Funcs[i])
	}
}

// ivsrPlan is one strength-reduction site: replace PtrAdd{Dst: orig, base, index:
// iv, stride} with a derived induction variable
// q = phi((preheader, base + k0*stride), (latch, q + c*stride)).
type ivsrPlan struct {
	orig      Vreg
	base      Val
	k0        Val
	c         int64
	stride    uint32
	header    BlockId
	preheader BlockId
	latch     BlockId
}

func ivsrFunc(f *Func) {
	cfg := newCfg(f)
	dom := newDomTree(f, cfg)
	loops := newLoopForest(f, cfg, dom)
	defBlock := defBlocks(f)

	var plans []ivsrPlan
	for li := range loops.Loops {
		l := &loops.Loops[li]
		if len(l.Latches) != 1 {
			continue
		}
		header, latch := l.Header, l.Latches[0]
		preheader := dom.Idom[header]
		if preheader == blockNone {
			continue
		}
		if _, inLoop := l.Body[preheader]; inLoop {
			continue
		}
		// The header's predecessors must be exactly {preheader, latch}, so a derived
		// phi with those two args has the right arity and q0 (placed in the preheader)
		// is on the only entry edge.
		preds := cfg.Preds[header]
		if len(preds) != 2 || !slices.Contains(preds, preheader) || !slices.Contains(preds, latch) {
			continue
		}
		for pi := range f.Blocks[header].Phis {
			phi := &f.Blocks[header].Phis[pi]
			k0, ok0 := phiArg(phi, preheader)
			next, ok1 := phiArg(phi, latch)
			if !ok0 || !ok1 {
				continue
			}
			knext, isReg := next.AsReg()
			if !isReg {
				continue
			}
			c, ok := ivStep(f, l.Body, knext, phi.Dst)
			if !ok {
				continue
			}
			for b := range l.Body {
				for _, inst := range f.Blocks[b].Insts {
					pa, ok := inst.(*PtrAdd)
					if !ok {
						continue
					}
					if idx, isReg := pa.Index.AsReg(); !isReg || idx != phi.Dst {
						continue
					}
					if !invariant(pa.Base, defBlock, l.Body) {
						continue
					}
					plans = append(plans, ivsrPlan{
						orig: pa.Dst, base: pa.Base, k0: k0, c: c, stride: pa.Stride,
						header: header, preheader: preheader, latch: latch,
					})
				}
			}
		}
	}

	// Skip a plan whose base is itself another plan's reduced PtrAdd (a chained 2D
	// access a[i][j] where both indices are induction variables): the inner one still
	// reduces, and the outer keeps using the inner's derived IV. This keeps every
	// applied plan's base a stable loop-invariant value that dominates the preheader,
	// so base + k0*stride there is well-formed and no plan's base is invalidated by a
	// prior plan's rewrite.
	origs := make(map[Vreg]struct{}, len(plans))
	for _, p := range plans {
		origs[p.orig] = struct{}{}
	}
	plans = slices.DeleteFunc(plans, func(p ivsrPlan) bool {
		r, ok := p.base.AsReg()
		if !ok {
			return false
		}
		_, isReduced := origs[r]
		return isReduced
	})

	for _, p := range plans {
		applyIVSR(f, p)
	}
}

// applyIVSR rewrites one site: it adds q0 in the preheader, q's step in the latch,
// the derived header phi, drops the original PtrAdd, and routes its uses through q.
func applyIVSR(f *Func, p ivsrPlan) {
	q0 := freshVreg(f)    // base + k0*stride, in the preheader
	qnext := freshVreg(f) // q + c*stride, in the latch
	q := freshVreg(f)     // the derived induction variable (header phi)

	f.Blocks[p.preheader].Insts = append(f.Blocks[p.preheader].Insts,
		&PtrAdd{Dst: q0, Base: p.base, Index: p.k0, Stride: p.stride})
	f.Blocks[p.latch].Insts = append(f.Blocks[p.latch].Insts,
		&PtrAdd{Dst: qnext, Base: RegVal(q), Index: ImmIntVal(p.c), Stride: p.stride})
	f.Blocks[p.header].Phis = append(f.Blocks[p.header].Phis, Phi{
		Dst: q, Ty: TyPtr,
		Args: []PhiArg{{Pred: p.preheader, Val: RegVal(q0)}, {Pred: p.latch, Val: RegVal(qnext)}},
	})

	// Drop the original PtrAdd and route its uses through the derived IV.
	for bi := range f.Blocks {
		f.Blocks[bi].Insts = slices.DeleteFunc(f.Blocks[bi].Insts, func(inst Inst) bool {
			d, ok := InstDef(inst)
			return ok && d == p.orig
		})
	}
	replaceAllUses(f, p.orig, RegVal(q))
}

// phiArg returns the phi's argument value flowing in from predecessor pred, if any.
func phiArg(phi *Phi, pred BlockId) (Val, bool) {
	for _, a := range phi.Args {
		if a.Pred == pred {
			return a.Val, true
		}
	}
	return Val{}, false
}

// ivStep returns c if knext (a basic IV's latch value) is defined in the loop body
// as k + c (or c + k) for a constant integer c.
func ivStep(f *Func, body map[BlockId]struct{}, knext, k Vreg) (int64, bool) {
	for b := range body {
		for _, inst := range f.Blocks[b].Insts {
			bin, ok := inst.(*Bin)
			if !ok || bin.Dst != knext || bin.Op != BinAdd || bin.Ty.IsFloat() {
				continue
			}
			if bin.Lhs == RegVal(k) && bin.Rhs.Kind == ValImmInt {
				return bin.Rhs.Int, true
			}
			if bin.Rhs == RegVal(k) && bin.Lhs.Kind == ValImmInt {
				return bin.Lhs.Int, true
			}
		}
	}
	return 0, false
}

// invariant reports whether v is loop-invariant: an immediate, or a register
// defined outside the loop body.
func invariant(v Val, defBlock []BlockId, body map[BlockId]struct{}) bool {
	r, ok := v.AsReg()
	if !ok {
		return true
	}
	db := defBlock[r]
	if db == blockNone {
		return true
	}
	_, inLoop := body[db]
	return !inLoop
}

// freshVreg allocates a new vreg in f.
func freshVreg(f *Func) Vreg {
	v := f.NVregs
	f.NVregs++
	return v
}
