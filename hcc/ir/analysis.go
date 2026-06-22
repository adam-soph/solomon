// Pure IR analyses shared by IR consumers (the loop optimizer and register
// allocator, when ported): the CFG, dominator tree, and natural-loop forest. They
// rely on the backend-wide invariant that a block's id equals its index in
// Func.Blocks, and read only terminators, so they work on either SSA or phi-free IR.
//
// The operand/def vreg walkers are not duplicated here: InstDef / InstForEachUse /
// TermForEachUse already serve that role.

package ir

import "slices"

// blockNone marks an absent block id (unreachable, or no immediate dominator yet).
const blockNone = ^uint32(0)

// cfg is the control-flow graph of one function: per-block successor / predecessor
// lists and a reverse-postorder numbering from the entry.
type cfg struct {
	Succs [][]BlockId
	Preds [][]BlockId
	// Rpo lists blocks in reverse postorder from the entry (unreachable blocks absent).
	Rpo []BlockId
	// RpoIndex is each block's index in Rpo, or blockNone if it is unreachable.
	RpoIndex []uint32
}

// newCfg builds the control-flow graph of f.
func newCfg(f *Func) *cfg {
	nb := len(f.Blocks)
	succs := make([][]BlockId, nb)
	for i := range f.Blocks {
		s := TermSuccessors(f.Blocks[i].Term)
		slices.Sort(s)
		s = slices.Compact(s)
		succs[i] = s
	}
	preds := make([][]BlockId, nb)
	for i, ss := range succs {
		for _, s := range ss {
			preds[s] = append(preds[s], BlockId(i))
		}
	}
	// Iterative postorder DFS from the entry, then reverse.
	rpo := make([]BlockId, 0, nb)
	visited := make([]bool, nb)
	type frame struct {
		b   BlockId
		idx int
	}
	stack := []frame{{f.Entry, 0}}
	visited[f.Entry] = true
	for len(stack) > 0 {
		top := &stack[len(stack)-1]
		if top.idx < len(succs[top.b]) {
			s := succs[top.b][top.idx]
			top.idx++
			if !visited[s] {
				visited[s] = true
				stack = append(stack, frame{s, 0})
			}
		} else {
			rpo = append(rpo, top.b)
			stack = stack[:len(stack)-1]
		}
	}
	slices.Reverse(rpo)
	rpoIndex := make([]uint32, nb)
	for i := range rpoIndex {
		rpoIndex[i] = blockNone
	}
	for k, b := range rpo {
		rpoIndex[b] = uint32(k)
	}
	return &cfg{Succs: succs, Preds: preds, Rpo: rpo, RpoIndex: rpoIndex}
}

// domTree is the dominator tree, by the Cooper–Harvey–Kennedy iterative algorithm.
// Idom[b] is the immediate dominator of b (the entry is its own idom); blockNone
// marks an unreachable block.
type domTree struct {
	Idom []BlockId
}

// newDomTree builds the dominator tree of f from its CFG.
func newDomTree(f *Func, cfg *cfg) *domTree {
	nb := len(f.Blocks)
	idom := make([]BlockId, nb)
	for i := range idom {
		idom[i] = blockNone
	}
	idom[f.Entry] = f.Entry
	changed := true
	for changed {
		changed = false
		for _, b := range cfg.Rpo {
			if b == f.Entry {
				continue
			}
			newIdom := BlockId(blockNone)
			for _, p := range cfg.Preds[b] {
				if idom[p] == blockNone {
					continue // predecessor not yet processed
				}
				if newIdom == blockNone {
					newIdom = p
				} else {
					newIdom = intersect(p, newIdom, idom, cfg.RpoIndex)
				}
			}
			if newIdom != blockNone && idom[b] != newIdom {
				idom[b] = newIdom
				changed = true
			}
		}
	}
	return &domTree{Idom: idom}
}

// dominates reports whether a dominates b (reflexive: a dominates itself). False if
// b is unreachable.
func (d *domTree) dominates(a, b BlockId) bool {
	if d.Idom[b] == blockNone {
		return false
	}
	x := b
	for {
		if x == a {
			return true
		}
		i := d.Idom[x]
		if i == x {
			return false // reached the entry without meeting a
		}
		x = i
	}
}

// intersect walks two dominator-tree fingers up to their common ancestor, using RPO
// numbers (a deeper block has a larger RPO index, so it is the one that walks up).
func intersect(a, b BlockId, idom []BlockId, rpoIndex []uint32) BlockId {
	for a != b {
		for rpoIndex[a] > rpoIndex[b] {
			a = idom[a]
		}
		for rpoIndex[b] > rpoIndex[a] {
			b = idom[b]
		}
	}
	return a
}

// naturalLoop is a natural loop: a Header (which dominates the whole loop), its
// back-edge Latches, and the Body (every block that can reach a latch without
// leaving through the header — header and latches included).
type naturalLoop struct {
	Header  BlockId
	Latches []BlockId
	Body    map[BlockId]struct{}
}

// loopForest is the natural loops of a function plus a per-block nesting depth (how
// many loop bodies contain each block).
type loopForest struct {
	Loops []naturalLoop
	Depth []uint32
}

// newLoopForest finds the natural loops of f.
func newLoopForest(f *Func, cfg *cfg, dom *domTree) *loopForest {
	nb := len(f.Blocks)
	byHeader := map[BlockId]*naturalLoop{}
	for u := BlockId(0); int(u) < nb; u++ {
		if cfg.RpoIndex[u] == blockNone {
			continue // unreachable
		}
		for _, v := range cfg.Succs[u] {
			if !dom.dominates(v, u) {
				continue // not a back-edge
			}
			lp, ok := byHeader[v]
			if !ok {
				lp = &naturalLoop{Header: v, Body: map[BlockId]struct{}{v: {}}}
				byHeader[v] = lp
			}
			lp.Latches = append(lp.Latches, u)
			// Backward reachability from the latch, never expanding through the header.
			lp.Body[u] = struct{}{}
			stack := []BlockId{u}
			for len(stack) > 0 {
				x := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				if x == v {
					continue
				}
				for _, p := range cfg.Preds[x] {
					if _, seen := lp.Body[p]; !seen {
						lp.Body[p] = struct{}{}
						stack = append(stack, p)
					}
				}
			}
		}
	}
	loops := make([]naturalLoop, 0, len(byHeader))
	for _, lp := range byHeader {
		loops = append(loops, *lp)
	}
	depth := make([]uint32, nb)
	for i := range loops {
		for b := range loops[i].Body {
			depth[b]++
		}
	}
	return &loopForest{Loops: loops, Depth: depth}
}
