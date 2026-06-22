// Common-subexpression elimination on the SSA IR, run by Lower; the interpreter and
// the native backends consume the same optimized IR. Three rewrites
// in one dominator-tree walk:
//
//   - No-op cast elimination / copy propagation. A Cast between two 8-byte
//     integer-class types (I64/U64/Ptr) is a machine no-op, and a Mov is a plain
//     copy. Both are replaced by their source everywhere.
//   - Value numbering of pure instructions (Bin/Un/Cmp/Cast/PtrAdd and the address
//     producers): a redundant computation whose identical predecessor dominates it
//     is dropped and its uses redirected. Commutative operands are canonicalized.
//   - Block-local redundant-load elimination. A Load from an address already loaded
//     (same address value + width) earlier, with no intervening memory write or
//     call, reuses the prior result; any Store/Mem*/Call/Prim/Try* invalidates the
//     table. Extended across a single-predecessor edge via per-block exit sets.
//
// Soundness rests on SSA + dominance: a substituted-in value is defined by an
// instruction that dominates every rewritten use. Verify re-checks the result.

package ir

import "maps"

// CSE runs common-subexpression elimination over every function in p, in place.
func CSE(p *Program) {
	for i := range p.Funcs {
		cseFunc(&p.Funcs[i])
	}
}

// vkey is a hashable operand key (Val is not directly comparable as a map key in a
// meaningful way across kinds — this canonicalizes it).
type vkey struct {
	tag uint8
	n   int64
}

func valKey(v Val) vkey {
	switch v.Kind {
	case ValReg:
		return vkey{0, int64(v.Reg)}
	case ValImmInt:
		return vkey{1, v.Int}
	default: // ValImmF64
		return vkey{2, int64(v.Bits)}
	}
}

func vkeyLE(a, b vkey) bool {
	if a.tag != b.tag {
		return a.tag < b.tag
	}
	return a.n <= b.n
}

// cseKey is the value-number key for a pure instruction: operator + types +
// resolved operands, flattened into one comparable struct usable as a map key.
// kind discriminates the variant; only the fields relevant to that kind are set.
type cseKey struct {
	kind   uint8
	a, b   uint8 // op / ty / to / from
	signed bool
	o1, o2 vkey   // operand keys
	i1, i2 uint32 // slot / global / off / str / stride
	s      string // FuncAddr name
}

const (
	keyBin uint8 = iota + 1
	keyUn
	keyCmp
	keyCast
	keyPtrAdd
	keySlotAddr
	keyGlobalAddr
	keyStrAddr
	keyFuncAddr
)

// loadKey identifies an available load: a resolved address key plus a width tag.
type loadKey struct {
	addr vkey
	ty   uint8
}

// isNoopCast reports whether an 8-byte integer-class cast (I64/U64/Ptr →
// I64/U64/Ptr) carries the same bits — both backends emit no instruction for it.
func isNoopCast(to, from Ty) bool {
	return !to.IsFloat() && !from.IsFloat() && to.Size() == 8 && from.Size() == 8
}

// resolve follows the substitution chain to the canonical value (acyclic: each
// entry points at a strictly-earlier dominating definition).
func resolve(subst []*Val, v Val) Val {
	cur := v
	for cur.Kind == ValReg {
		s := subst[cur.Reg]
		if s != nil && *s != cur {
			cur = *s
		} else {
			break
		}
	}
	return cur
}

// makeKey builds the value-number key for inst with operands resolved through
// subst, or false for instructions not value-numbered here. Commutative operators
// sort their operand keys so `a op b` and `b op a` share a key.
func makeKey(inst Inst, subst []*Val) (cseKey, bool) {
	r := func(v Val) vkey { return valKey(resolve(subst, v)) }
	switch x := inst.(type) {
	case *Bin:
		a, b := r(x.Lhs), r(x.Rhs)
		switch x.Op {
		case BinAdd, BinMul, BinBitAnd, BinBitOr, BinBitXor:
			if !vkeyLE(a, b) {
				a, b = b, a
			}
		}
		return cseKey{kind: keyBin, a: uint8(x.Op), b: uint8(x.Ty), signed: x.Signed, o1: a, o2: b}, true
	case *Un:
		return cseKey{kind: keyUn, a: uint8(x.Op), b: uint8(x.Ty), o1: r(x.Src)}, true
	case *Cmp:
		a, b := r(x.Lhs), r(x.Rhs)
		switch x.Op {
		case CmpEq, CmpNe:
			if !vkeyLE(a, b) {
				a, b = b, a
			}
		}
		return cseKey{kind: keyCmp, a: uint8(x.Op), b: uint8(x.Ty), signed: x.Signed, o1: a, o2: b}, true
	case *Cast:
		return cseKey{kind: keyCast, a: uint8(x.To), b: uint8(x.From), o1: r(x.Src)}, true
	case *PtrAdd:
		return cseKey{kind: keyPtrAdd, o1: r(x.Base), o2: r(x.Index), i1: x.Stride}, true
	case *SlotAddr:
		return cseKey{kind: keySlotAddr, i1: x.Slot, i2: x.Off}, true
	case *GlobalAddr:
		return cseKey{kind: keyGlobalAddr, i1: x.Global, i2: x.Off}, true
	case *StrAddr:
		return cseKey{kind: keyStrAddr, i1: x.Str}, true
	case *FuncAddr:
		return cseKey{kind: keyFuncAddr, s: x.Func}, true
	default:
		return cseKey{}, false
	}
}

func cseFunc(f *Func) {
	n := int(f.NVregs)
	if n == 0 || len(f.Blocks) == 0 {
		return
	}
	cfg := newCfg(f)
	dom := newDomTree(f, cfg)

	// Dominator-tree children, for the scoped pre-order walk. Unreachable blocks have
	// no immediate dominator (idom == blockNone); they are skipped here.
	children := make([][]BlockId, len(f.Blocks))
	for b := range f.Blocks {
		id := BlockId(b)
		if id != f.Entry && dom.Idom[b] != blockNone {
			children[dom.Idom[b]] = append(children[dom.Idom[b]], id)
		}
	}

	subst := make([]*Val, n)
	removed := make([][]bool, len(f.Blocks))
	for bi := range f.Blocks {
		removed[bi] = make([]bool, len(f.Blocks[bi].Insts))
	}
	avail := map[cseKey]Val{}
	// Loads available at each block's exit (after its clobbers), so a single-pred
	// block can inherit them (no merge ⇒ the predecessor is the only way in).
	exitLoads := make([]map[loadKey]Val, len(f.Blocks))
	for i := range exitLoads {
		exitLoads[i] = map[loadKey]Val{}
	}

	// Explicit stack of steps: enter = process + queue children; !enter = pop the
	// keys this block added (scope unwind). The added lists ride alongside.
	type step struct {
		enter bool
		block BlockId
		keys  []cseKey
	}
	stack := []step{{enter: true, block: f.Entry}}
	for len(stack) > 0 {
		s := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if !s.enter {
			for _, k := range s.keys {
				delete(avail, k)
			}
			continue
		}
		bi := int(s.block)
		var added []cseKey
		// Available loads, seeded from the sole predecessor's exit set, else empty.
		var loads map[loadKey]Val
		if preds := cfg.Preds[bi]; len(preds) == 1 {
			loads = maps.Clone(exitLoads[preds[0]])
		} else {
			loads = map[loadKey]Val{}
		}
		for i := range f.Blocks[bi].Insts {
			inst := f.Blocks[bi].Insts[i]
			switch x := inst.(type) {
			case *Mov:
				rv := resolve(subst, x.Src)
				subst[x.Dst] = &rv
				removed[bi][i] = true
				continue
			case *Cast:
				if isNoopCast(x.To, x.From) {
					rv := resolve(subst, x.Src)
					subst[x.Dst] = &rv
					removed[bi][i] = true
					continue
				}
				// A non-no-op cast falls through to value numbering below.
			case *Load:
				k := loadKey{addr: valKey(resolve(subst, x.Addr)), ty: uint8(x.Ty)}
				if v, ok := loads[k]; ok {
					vc := v
					subst[x.Dst] = &vc
					removed[bi][i] = true
				} else {
					loads[k] = RegVal(x.Dst)
				}
				continue
			case *Store, *MemCpy, *MemZero, *Call, *PrimInst, *TryBegin, *TryEnd:
				clear(loads)
				continue
			}
			// Value numbering: Bin/Un/Cmp/PtrAdd/address producers, and non-no-op Cast.
			if key, ok := makeKey(inst, subst); ok {
				dst, _ := InstDef(inst)
				if rep, found := avail[key]; found {
					rc := rep
					subst[dst] = &rc
					removed[bi][i] = true
				} else {
					avail[key] = RegVal(dst)
					added = append(added, key)
				}
			}
		}
		exitLoads[bi] = loads
		stack = append(stack, step{enter: false, keys: added})
		for _, c := range children[bi] {
			stack = append(stack, step{enter: true, block: c})
		}
	}

	// Rewrite every surviving operand through the final substitution, and drop the
	// removed instructions.
	for bi := range f.Blocks {
		b := &f.Blocks[bi]
		kept := make([]Inst, 0, len(b.Insts))
		for i, in := range b.Insts {
			if !removed[bi][i] {
				kept = append(kept, in)
			}
		}
		b.Insts = kept
		for _, in := range b.Insts {
			InstForEachUseMut(in, func(v *Val) { *v = resolve(subst, *v) })
		}
		for pi := range b.Phis {
			for ai := range b.Phis[pi].Args {
				b.Phis[pi].Args[ai].Val = resolve(subst, b.Phis[pi].Args[ai].Val)
			}
		}
		TermForEachUseMut(b.Term, func(v *Val) { *v = resolve(subst, *v) })
	}
}
