package ir

import "slices"

// PruneUnreachable removes every function the program entry cannot reach, leaving
// only the code an execution could actually run. This is whole-program (function-
// granularity) dead-code elimination — the companion to DCE: PruneUnreachable drops
// whole uncalled functions, while DCE drops dead instructions inside the functions
// that remain. Neither subsumes the other.
//
// Reachability follows the call graph from @entry. Within a reachable function, two
// instructions extend it:
//
//   - a direct Call (Callee.Kind == CalleeDirect) reaches its named callee, and
//   - a FuncAddr reaches the function whose address it takes — once a function's
//     address escapes it may be invoked through an indirect Call, which names no
//     target.
//
// Indirect calls are therefore covered by the rule "every address-taken function is
// reachable," which is conservative (it may keep a function that is never actually
// called) but always sound: a function callable indirectly must have had its address
// materialised by a FuncAddr somewhere. Globals are zero-initialised BSS and string
// literals hold no code, so neither can anchor a function; only @entry does.
//
// It is safe to run more than once and at any point after lowering: it recomputes
// reachability from scratch, and the surviving set is referentially closed (a kept
// function's direct calls and FuncAddrs all resolve to kept functions), so the
// pruned program still verifies.
func PruneUnreachable(p *Program) {
	idx := make(map[string]int, len(p.Funcs))
	for i := range p.Funcs {
		idx[p.Funcs[i].Name] = i
	}
	// Without an entry there is nothing to anchor reachability to; leave the program
	// untouched rather than deleting every function.
	if _, ok := idx[ENTRY]; !ok {
		return
	}

	reached := make(map[string]bool, len(p.Funcs))
	var work []string
	mark := func(name string) {
		if _, ok := idx[name]; !ok {
			return // a primitive or otherwise bodiless name: nothing to keep
		}
		if !reached[name] {
			reached[name] = true
			work = append(work, name)
		}
	}

	mark(ENTRY)
	for len(work) > 0 {
		f := &p.Funcs[idx[work[len(work)-1]]]
		work = work[:len(work)-1]
		for bi := range f.Blocks {
			for _, inst := range f.Blocks[bi].Insts {
				switch in := inst.(type) {
				case *Call:
					if in.Callee.Kind == CalleeDirect {
						mark(in.Callee.Name)
					}
				case *FuncAddr:
					mark(in.Func)
				}
			}
		}
	}

	p.Funcs = slices.DeleteFunc(p.Funcs, func(f Func) bool { return !reached[f.Name] })
}
