// Package ssa holds the out-of-SSA transform the code generators run before
// register allocation and instruction selection: it removes phi nodes by
// inserting explicit copies (ir.Mov) on control-flow edges, so the IR a backend
// consumes is phi-free. The interpreter keeps phis and never runs this; it is a
// backend-only step (LLVM calls it PHI elimination).
package ssa

import "github.com/adam-soph/solomon/hcc/ir"

// Deconstruct returns a phi-free copy of f with copies inserted on edges. It
// does not mutate f, so the same lowered program can also be run on the oracle.
//
// Critical edges (a predecessor with multiple successors targeting a block with
// multiple predecessors) are split first, so each phi copy has an unambiguous
// home. Parallel-copy hazards are avoided by reading every source into a fresh
// temporary vreg before writing any destination.
func Deconstruct(f *ir.Func) *ir.Func {
	out := cloneFunc(f)
	splitCriticalEdges(out)
	insertCopies(out)
	return out
}

func cloneFunc(f *ir.Func) *ir.Func {
	g := *f
	g.Blocks = make([]ir.Block, len(f.Blocks))
	for i, b := range f.Blocks {
		nb := ir.Block{ID: b.ID, Term: b.Term}
		nb.Phis = append([]ir.Phi(nil), b.Phis...)
		nb.Insts = append([]ir.Inst(nil), b.Insts...)
		// Terminators are pointers; copy the ones we retarget so we don't mutate f.
		nb.Term = cloneTerm(b.Term)
		g.Blocks[i] = nb
	}
	return &g
}

func cloneTerm(t ir.Term) ir.Term {
	switch t := t.(type) {
	case *ir.Br:
		c := *t
		return &c
	case *ir.CondBr:
		c := *t
		return &c
	case *ir.Switch:
		c := *t
		c.Cases = append([]ir.SwitchCase(nil), t.Cases...)
		return &c
	case *ir.RetTerm:
		c := *t
		return &c
	case *ir.Throw:
		c := *t
		return &c
	default:
		return t
	}
}

// predecessors maps each block to the list of block ids that branch to it.
func predecessors(f *ir.Func) map[ir.BlockId][]ir.BlockId {
	preds := map[ir.BlockId][]ir.BlockId{}
	for i := range f.Blocks {
		b := &f.Blocks[i]
		for _, s := range ir.TermSuccessors(b.Term) {
			preds[s] = append(preds[s], b.ID)
		}
	}
	return preds
}

func blockIndex(f *ir.Func) map[ir.BlockId]int {
	idx := map[ir.BlockId]int{}
	for i := range f.Blocks {
		idx[f.Blocks[i].ID] = i
	}
	return idx
}

// splitCriticalEdges inserts an empty block on every critical edge.
func splitCriticalEdges(f *ir.Func) {
	preds := predecessors(f)
	idx := blockIndex(f)
	nextID := maxBlockID(f) + 1

	for pi := range f.Blocks {
		p := &f.Blocks[pi]
		succs := ir.TermSuccessors(p.Term)
		if len(succs) < 2 {
			continue
		}
		for _, s := range succs {
			if len(preds[s]) < 2 {
				continue
			}
			// Critical edge p->s: create p -> mid -> s.
			mid := ir.Block{ID: nextID, Term: &ir.Br{Target: s}}
			nextID++
			retarget(p.Term, s, mid.ID)
			// Fix the successor's phi predecessors from p to mid.
			si := idx[s]
			for k := range f.Blocks[si].Phis {
				phi := &f.Blocks[si].Phis[k]
				for ai := range phi.Args {
					if phi.Args[ai].Pred == p.ID {
						phi.Args[ai].Pred = mid.ID
					}
				}
			}
			f.Blocks = append(f.Blocks, mid)
			// preds/idx are now stale for s but we only consult them for the
			// original blocks; recompute lazily is unnecessary here because each
			// original critical edge is handled once.
			idx[mid.ID] = len(f.Blocks) - 1
		}
	}
}

func maxBlockID(f *ir.Func) ir.BlockId {
	var m ir.BlockId
	for i := range f.Blocks {
		if f.Blocks[i].ID > m {
			m = f.Blocks[i].ID
		}
	}
	return m
}

func retarget(t ir.Term, from, to ir.BlockId) {
	switch t := t.(type) {
	case *ir.Br:
		if t.Target == from {
			t.Target = to
		}
	case *ir.CondBr:
		if t.T == from {
			t.T = to
		}
		if t.F == from {
			t.F = to
		}
	case *ir.Switch:
		for i := range t.Cases {
			if t.Cases[i].Block == from {
				t.Cases[i].Block = to
			}
		}
		if t.Default == from {
			t.Default = to
		}
	}
}

// copy is one parallel assignment dst = src performed on an edge.
type copyOp struct {
	dst ir.Vreg
	ty  ir.Ty
	src ir.Val
}

// insertCopies replaces phis with edge copies, materialized as ir.Mov sequences.
func insertCopies(f *ir.Func) {
	idx := blockIndex(f)
	succCount := map[ir.BlockId]int{}
	for i := range f.Blocks {
		succCount[f.Blocks[i].ID] = len(ir.TermSuccessors(f.Blocks[i].Term))
	}

	// Gather, per successor block, the copies needed from each predecessor.
	type edge struct{ pred, succ ir.BlockId }
	edgeCopies := map[edge][]copyOp{}
	for si := range f.Blocks {
		s := &f.Blocks[si]
		for _, phi := range s.Phis {
			for _, arg := range phi.Args {
				e := edge{arg.Pred, s.ID}
				edgeCopies[e] = append(edgeCopies[e], copyOp{dst: phi.Dst, ty: phi.Ty, src: arg.Val})
			}
		}
		s.Phis = nil
	}

	for e, cops := range edgeCopies {
		movs := lowerParallelCopy(f, cops)
		if succCount[e.pred] == 1 {
			// Append before the predecessor's terminator.
			pi := idx[e.pred]
			f.Blocks[pi].Insts = append(f.Blocks[pi].Insts, movs...)
		} else {
			// Predecessor has multiple successors; the edge is non-critical, so the
			// successor has this single predecessor — prepend at the successor.
			si := idx[e.succ]
			f.Blocks[si].Insts = append(movs, f.Blocks[si].Insts...)
		}
	}
}

// lowerParallelCopy turns a set of simultaneous dst=src copies into a sequence of
// ir.Mov that is safe regardless of overlap: read every source into a fresh temp
// vreg, then write every destination.
func lowerParallelCopy(f *ir.Func, cops []copyOp) []ir.Inst {
	if len(cops) == 0 {
		return nil
	}
	if len(cops) == 1 {
		return []ir.Inst{&ir.Mov{Dst: cops[0].dst, Ty: cops[0].ty, Src: cops[0].src}}
	}
	var movs []ir.Inst
	temps := make([]ir.Vreg, len(cops))
	for i, c := range cops {
		t := f.NVregs
		f.NVregs++
		temps[i] = t
		movs = append(movs, &ir.Mov{Dst: t, Ty: c.ty, Src: c.src})
	}
	for i, c := range cops {
		movs = append(movs, &ir.Mov{Dst: c.dst, Ty: c.ty, Src: ir.RegVal(temps[i])})
	}
	return movs
}
