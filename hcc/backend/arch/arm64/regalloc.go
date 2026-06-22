package arm64

import (
	"sort"

	"github.com/adam-soph/solomon/hcc/ir"
)

// Global register allocation by linear scan (Poletto & Sarkar). Each vreg gets a
// single live interval over a linearization of the function; intervals are walked
// in order of increasing start and assigned a physical register, spilling to the
// vreg's home stack slot when registers run out. A value lives in its assigned
// register for its whole range — so a loop-carried value stays in a register
// across iterations instead of round-tripping its slot every time, which the
// previous per-block cache could not avoid.
//
// Calls clobber the caller-saved registers, so a value whose interval spans a
// call must get a callee-saved register (saved/restored in the prologue) or be
// spilled; a value that never spans a call prefers a caller-saved register.

// Register pools. Caller-saved are free to clobber across our own code but not
// across a call; callee-saved survive calls but must be saved/restored if used.
// x0/d0 (arg/ret), x8 (sret), x9-x11/d16-d17 (fixed scratch), x16-x18 (IP /
// platform), x29/x30/sp, and the callee-saved-but-reserved d-regs are excluded.
var (
	callerInt = []Reg{X1, X2, X3, X4, X5, X6, X7, X12, X13, X14, X15}
	calleeInt = []Reg{X19, X20, X21, X22, X23, X24, X25, X26, X27, X28}
	callerFp  = []Reg{1, 2, 3, 4, 5, 6, 7, 18, 19, 20, 21, 22, 23}
	calleeFp  = []Reg{8, 9, 10, 11, 12, 13, 14, 15}
)

const spilled = Reg(0xffffffff) // sentinel: the vreg lives only in its slot

type interval struct {
	v           ir.Vreg
	lo, hi      int
	float       bool
	crossesCall bool
}

// allocation is the result of the scan: a physical register per vreg (or the
// spilled sentinel), and the callee-saved registers actually used.
type allocation struct {
	reg         map[ir.Vreg]Reg
	usedCalleeI []Reg
	usedCalleeF []Reg
}

func (a *allocation) of(v ir.Vreg) (Reg, bool) {
	r, ok := a.reg[v]
	if !ok || r == spilled {
		return 0, false
	}
	return r, true
}

// linearScan computes intervals from liveness and assigns registers.
func linearScan(f *ir.Func) *allocation {
	liveIn, liveOut := computeLiveness(f)
	class := vregClasses(f)

	// Point numbering: point 0 is the synthetic entry (parameter defs); each block
	// occupies a contiguous [start,end] range over its instructions + terminator.
	pt := 1
	blockStart := map[ir.BlockId]int{}
	blockEnd := map[ir.BlockId]int{}
	defPt := map[ir.Vreg]int{}
	usePt := map[ir.Vreg][]int{}
	var callPts []int

	for bi := range f.Blocks {
		b := &f.Blocks[bi]
		blockStart[b.ID] = pt
		for _, inst := range b.Insts {
			ir.InstForEachUse(inst, func(v ir.Val) {
				if r, ok := v.AsReg(); ok {
					usePt[r] = append(usePt[r], pt)
				}
			})
			if d, ok := ir.InstDef(inst); ok {
				if _, seen := defPt[d]; !seen {
					defPt[d] = pt
				}
			}
			switch in := inst.(type) {
			case *ir.Call, *ir.PrimInst:
				callPts = append(callPts, pt)
			case *ir.Bin:
				if in.Op == ir.BinPow {
					callPts = append(callPts, pt) // lowers to a `bl _pow`
				}
			}
			pt++
		}
		ir.TermForEachUse(b.Term, func(v ir.Val) {
			if r, ok := v.AsReg(); ok {
				usePt[r] = append(usePt[r], pt)
			}
		})
		blockEnd[b.ID] = pt
		pt++
	}
	for _, p := range f.Params {
		if _, seen := defPt[p.Vreg]; !seen {
			defPt[p.Vreg] = 0 // parameters are defined at entry
		}
	}

	// Build one conservative interval per vreg, covering every point at which it is
	// live (live-in => from block start, live-out => to block end, plus def/use).
	ivByV := map[ir.Vreg]*interval{}
	get := func(v ir.Vreg) *interval {
		iv := ivByV[v]
		if iv == nil {
			iv = &interval{v: v, lo: 1 << 30, hi: -1, float: class[v]}
			ivByV[v] = iv
		}
		return iv
	}
	extend := func(v ir.Vreg, p int) {
		iv := get(v)
		if p < iv.lo {
			iv.lo = p
		}
		if p > iv.hi {
			iv.hi = p
		}
	}
	for v, p := range defPt {
		extend(v, p)
	}
	for v, ps := range usePt {
		for _, p := range ps {
			extend(v, p)
		}
	}
	for bi := range f.Blocks {
		b := &f.Blocks[bi]
		for v := range liveIn[b.ID] {
			extend(v, blockStart[b.ID])
		}
		for v := range liveOut[b.ID] {
			extend(v, blockEnd[b.ID])
		}
	}

	intervals := make([]*interval, 0, len(ivByV))
	for _, iv := range ivByV {
		if iv.hi < iv.lo {
			continue
		}
		for _, p := range callPts {
			if iv.lo < p && p < iv.hi {
				iv.crossesCall = true
				break
			}
		}
		intervals = append(intervals, iv)
	}
	sort.Slice(intervals, func(i, j int) bool {
		if intervals[i].lo != intervals[j].lo {
			return intervals[i].lo < intervals[j].lo
		}
		return intervals[i].v < intervals[j].v
	})

	return scanIntervals(intervals)
}

type activeIv struct {
	iv     *interval
	reg    Reg
	callee bool
}

func scanIntervals(intervals []*interval) *allocation {
	a := &allocation{reg: map[ir.Vreg]Reg{}}
	freeCallerI := append([]Reg(nil), callerInt...)
	freeCalleeI := append([]Reg(nil), calleeInt...)
	freeCallerF := append([]Reg(nil), callerFp...)
	freeCalleeF := append([]Reg(nil), calleeFp...)
	usedCalleeI := map[Reg]bool{}
	usedCalleeF := map[Reg]bool{}
	var active []activeIv

	pop := func(pool *[]Reg) (Reg, bool) {
		if len(*pool) == 0 {
			return 0, false
		}
		r := (*pool)[len(*pool)-1]
		*pool = (*pool)[:len(*pool)-1]
		return r, true
	}

	for _, iv := range intervals {
		// Expire intervals that ended before this one starts.
		kept := active[:0]
		for _, ac := range active {
			if ac.iv.hi < iv.lo {
				switch {
				case ac.iv.float && ac.callee:
					freeCalleeF = append(freeCalleeF, ac.reg)
				case ac.iv.float:
					freeCallerF = append(freeCallerF, ac.reg)
				case ac.callee:
					freeCalleeI = append(freeCalleeI, ac.reg)
				default:
					freeCallerI = append(freeCallerI, ac.reg)
				}
			} else {
				kept = append(kept, ac)
			}
		}
		active = kept

		var reg Reg
		var callee, got bool
		if iv.float {
			if !iv.crossesCall {
				if reg, got = pop(&freeCallerF); !got {
					reg, got = pop(&freeCalleeF)
					callee = got
				}
			} else {
				reg, got = pop(&freeCalleeF)
				callee = got
			}
		} else {
			if !iv.crossesCall {
				if reg, got = pop(&freeCallerI); !got {
					reg, got = pop(&freeCalleeI)
					callee = got
				}
			} else {
				reg, got = pop(&freeCalleeI)
				callee = got
			}
		}

		if !got {
			a.reg[iv.v] = spilled // no register available: live in its slot
			continue
		}
		a.reg[iv.v] = reg
		if callee {
			if iv.float {
				usedCalleeF[reg] = true
			} else {
				usedCalleeI[reg] = true
			}
		}
		active = append(active, activeIv{iv: iv, reg: reg, callee: callee})
	}

	for r := range usedCalleeI {
		a.usedCalleeI = append(a.usedCalleeI, r)
	}
	for r := range usedCalleeF {
		a.usedCalleeF = append(a.usedCalleeF, r)
	}
	sort.Slice(a.usedCalleeI, func(i, j int) bool { return a.usedCalleeI[i] < a.usedCalleeI[j] })
	sort.Slice(a.usedCalleeF, func(i, j int) bool { return a.usedCalleeF[i] < a.usedCalleeF[j] })
	return a
}

// vregClasses maps each vreg to its register class (float vs integer/pointer).
func vregClasses(f *ir.Func) map[ir.Vreg]bool {
	class := map[ir.Vreg]bool{}
	set := func(v ir.Vreg, float bool) {
		if _, ok := class[v]; !ok {
			class[v] = float
		}
	}
	for _, p := range f.Params {
		set(p.Vreg, p.Ty.Kind == ir.ArgTyFloat)
	}
	for bi := range f.Blocks {
		for _, inst := range f.Blocks[bi].Insts {
			switch i := inst.(type) {
			case *ir.Bin:
				set(i.Dst, i.Ty.IsFloat())
			case *ir.Un:
				set(i.Dst, i.Ty.IsFloat())
			case *ir.Cmp:
				set(i.Dst, false)
			case *ir.Cast:
				set(i.Dst, i.To.IsFloat())
			case *ir.Mov:
				set(i.Dst, i.Ty.IsFloat())
			case *ir.Load:
				set(i.Dst, i.Ty.IsFloat())
			case *ir.SlotAddr:
				set(i.Dst, false)
			case *ir.GlobalAddr:
				set(i.Dst, false)
			case *ir.StrAddr:
				set(i.Dst, false)
			case *ir.FuncAddr:
				set(i.Dst, false)
			case *ir.PtrAdd:
				set(i.Dst, false)
			case *ir.Call:
				if i.Dst != nil {
					set(*i.Dst, i.Ret.Kind == ir.RetScalar && i.Ret.Ty.IsFloat())
				}
			case *ir.PrimInst:
				if i.Dst != nil {
					set(*i.Dst, false)
				}
			}
		}
	}
	return class
}

// computeLiveness is the backward dataflow used both to build intervals and to
// decide block-boundary spills. Returns liveIn and liveOut per block.
func computeLiveness(f *ir.Func) (liveIn, liveOut map[ir.BlockId]map[ir.Vreg]bool) {
	use := map[ir.BlockId]map[ir.Vreg]bool{}
	def := map[ir.BlockId]map[ir.Vreg]bool{}
	for bi := range f.Blocks {
		b := &f.Blocks[bi]
		u, d := map[ir.Vreg]bool{}, map[ir.Vreg]bool{}
		add := func(v ir.Val) {
			if r, ok := v.AsReg(); ok && !d[r] {
				u[r] = true
			}
		}
		for _, inst := range b.Insts {
			ir.InstForEachUse(inst, add)
			if dd, ok := ir.InstDef(inst); ok {
				d[dd] = true
			}
		}
		ir.TermForEachUse(b.Term, add)
		use[b.ID], def[b.ID] = u, d
	}

	liveIn = map[ir.BlockId]map[ir.Vreg]bool{}
	liveOut = map[ir.BlockId]map[ir.Vreg]bool{}
	for bi := range f.Blocks {
		liveIn[f.Blocks[bi].ID] = map[ir.Vreg]bool{}
		liveOut[f.Blocks[bi].ID] = map[ir.Vreg]bool{}
	}
	for changed := true; changed; {
		changed = false
		for bi := len(f.Blocks) - 1; bi >= 0; bi-- {
			b := &f.Blocks[bi]
			out := map[ir.Vreg]bool{}
			for _, s := range ir.TermSuccessors(b.Term) {
				for v := range liveIn[s] {
					out[v] = true
				}
			}
			in := map[ir.Vreg]bool{}
			for v := range use[b.ID] {
				in[v] = true
			}
			for v := range out {
				if !def[b.ID][v] {
					in[v] = true
				}
			}
			if len(out) != len(liveOut[b.ID]) || len(in) != len(liveIn[b.ID]) {
				changed = true
			}
			liveOut[b.ID], liveIn[b.ID] = out, in
		}
	}
	return liveIn, liveOut
}
