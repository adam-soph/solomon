package analysis

import (
	"sort"
	"strings"

	"github.com/adam-soph/solomon/hcc/ast"
	"github.com/adam-soph/solomon/lsp/protocol"
)

// Symbol is a top-level declaration recorded in the program Index, in the shape
// completion and hover want: a name, how to classify it, a one-line signature or
// type (Detail), and optional documentation.
type Symbol struct {
	Name   string
	Kind   protocol.CompletionItemKind
	Detail string
	Doc    string
}

// Index is the set of top-level declarations in a successfully parsed program,
// across the user's file and the injected prelude. It backs completion (the whole
// list) and hover (lookup by name). Built only on a clean parse; the server keeps
// the last good one so these features survive a transient edit error.
type Index struct {
	byName map[string]Symbol
	sorted []Symbol
}

// Lookup returns the symbol named name, if any.
func (ix *Index) Lookup(name string) (Symbol, bool) {
	if ix == nil {
		return Symbol{}, false
	}
	s, ok := ix.byName[name]
	return s, ok
}

// All returns every indexed symbol, sorted by name.
func (ix *Index) All() []Symbol {
	if ix == nil {
		return nil
	}
	return ix.sorted
}

// buildIndex collects every top-level function, class/union, and global variable in
// the program — prelude included — so stdlib names are completable. Definitions win
// over prototypes for the same name.
func buildIndex(prog *ast.Program) *Index {
	ix := &Index{byName: map[string]Symbol{}}
	put := func(s Symbol, preferOverPrototype bool) {
		if existing, ok := ix.byName[s.Name]; ok && !preferOverPrototype {
			// Keep a real definition we already recorded over a later prototype.
			if strings.HasSuffix(existing.Detail, ";") == false {
				return
			}
		}
		ix.byName[s.Name] = s
	}
	for _, item := range prog.Items {
		switch k := item.Kind.(type) {
		case *ast.FuncDef:
			if k.Name == "" {
				continue
			}
			detail := funcSignature(k)
			if k.IsPrototype() {
				detail += ";"
			}
			put(Symbol{
				Name:   k.Name,
				Kind:   protocol.CompletionKindFunction,
				Detail: detail,
			}, !k.IsPrototype())
		case *ast.ClassDef:
			if k.Name == "" {
				continue
			}
			kw := "class"
			if k.IsUnion {
				kw = "union"
			}
			detail := kw + " " + k.Name
			if k.Base != "" {
				detail += " : " + k.Base
			}
			ix.byName[k.Name] = Symbol{
				Name:   k.Name,
				Kind:   protocol.CompletionKindClass,
				Detail: detail,
			}
		case *ast.VarDecl:
			for _, d := range k.Decls {
				if d.Name == "" {
					continue
				}
				ix.byName[d.Name] = Symbol{
					Name:   d.Name,
					Kind:   protocol.CompletionKindVariable,
					Detail: ast.TypeString(d.Ty) + " " + d.Name,
				}
			}
		}
	}
	ix.sorted = make([]Symbol, 0, len(ix.byName))
	for _, s := range ix.byName {
		ix.sorted = append(ix.sorted, s)
	}
	sort.Slice(ix.sorted, func(i, j int) bool { return ix.sorted[i].Name < ix.sorted[j].Name })
	return ix
}

// documentSymbols builds the outline for the user's file (Span.File == 0), which
// excludes the injected prelude and any #include'd files. Functions, classes, and
// globals become top-level entries; class fields nest under their class.
func documentSymbols(prog *ast.Program, m *Mapper) []protocol.DocumentSymbol {
	var out []protocol.DocumentSymbol
	for _, item := range prog.Items {
		if item.Span.File != 0 {
			continue
		}
		switch k := item.Kind.(type) {
		case *ast.FuncDef:
			if k.Name == "" {
				continue
			}
			rng := m.SpanRange(item.Span)
			out = append(out, protocol.DocumentSymbol{
				Name:           k.Name,
				Detail:         funcSignature(k),
				Kind:           protocol.SymbolKindFunction,
				Range:          rng,
				SelectionRange: rng,
			})
		case *ast.ClassDef:
			if k.Name == "" {
				continue
			}
			rng := m.SpanRange(item.Span)
			kind := protocol.SymbolKindClass
			detail := "class"
			if k.IsUnion {
				detail = "union"
				kind = protocol.SymbolKindStruct
			}
			sym := protocol.DocumentSymbol{
				Name:           k.Name,
				Detail:         detail,
				Kind:           kind,
				Range:          rng,
				SelectionRange: rng,
			}
			for _, f := range k.Fields {
				if f.Name == "" {
					continue
				}
				frng := m.SpanRange(f.Span)
				sym.Children = append(sym.Children, protocol.DocumentSymbol{
					Name:           f.Name,
					Detail:         ast.TypeString(f.Ty),
					Kind:           protocol.SymbolKindField,
					Range:          frng,
					SelectionRange: frng,
				})
			}
			out = append(out, sym)
		case *ast.VarDecl:
			for _, d := range k.Decls {
				if d.Name == "" {
					continue
				}
				rng := m.SpanRange(d.Span)
				out = append(out, protocol.DocumentSymbol{
					Name:           d.Name,
					Detail:         ast.TypeString(d.Ty),
					Kind:           protocol.SymbolKindVariable,
					Range:          rng,
					SelectionRange: rng,
				})
			}
		}
	}
	return out
}

// funcSignature renders a function's prototype line, e.g. "I64 Add(I64 a, I64 b)".
func funcSignature(f *ast.FuncDef) string {
	var b strings.Builder
	b.WriteString(ast.TypeString(f.Ret))
	b.WriteByte(' ')
	b.WriteString(f.Name)
	b.WriteByte('(')
	for i, p := range f.Params {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(ast.TypeString(p.Ty))
		if p.Name != "" {
			b.WriteByte(' ')
			b.WriteString(p.Name)
		}
	}
	if f.Varargs {
		if len(f.Params) > 0 {
			b.WriteString(", ")
		}
		b.WriteString("...")
	}
	b.WriteByte(')')
	return b.String()
}
