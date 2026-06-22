// Package analysis is the bridge between editor documents and the HolyC compiler
// front-end. It runs lex -> preprocess -> parse -> sema -> layout (via hcc.Parse)
// over a document's text and turns the outcome into LSP-shaped results:
// diagnostics, a document outline, and a symbol index for hover/completion. It
// owns the position arithmetic (Mapper) that reconciles the compiler's one-based,
// byte-oriented positions with LSP's zero-based UTF-16 ones.
//
// The package is editor-agnostic — it depends on the compiler and on the protocol
// types, but not on the JSON-RPC transport — so it can be tested in isolation.
package analysis

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	hcc "github.com/adam-soph/solomon/hcc"
	"github.com/adam-soph/solomon/hcc/ast"
	"github.com/adam-soph/solomon/hcc/source"
	"github.com/adam-soph/solomon/hcc/token"
	"github.com/adam-soph/solomon/lsp/protocol"
)

// diagnosticSource labels diagnostics so the editor shows their origin.
const diagnosticSource = "hcc"

// Result is the outcome of analysing one document revision.
type Result struct {
	// OK is true when the front-end completed cleanly. When false, Symbols and
	// Index are nil and the caller should keep the previous good ones.
	OK bool
	// Diagnostics is every problem found in this revision (empty when OK).
	Diagnostics []protocol.Diagnostic
	// Symbols is the document outline; only set when OK.
	Symbols []protocol.DocumentSymbol
	// Index is the program-wide symbol table for hover/completion; only set when OK.
	Index *Index
}

// Analyze runs the front-end on text and reports the result. path is the document's
// filesystem path (used as the base directory for relative #include resolution; may
// be ""). triple is the target triple seeding the predefined macros.
//
// A panic anywhere in the front-end — a compiler bug provoked by mid-edit input —
// is recovered into a single diagnostic rather than taking the server down, so the
// editor stays responsive while a file is in a half-written state.
func Analyze(path, text, triple string) (res Result) {
	m := NewMapper(text)
	defer func() {
		if r := recover(); r != nil {
			res = Result{
				OK: false,
				Diagnostics: []protocol.Diagnostic{{
					Range:    protocol.Range{},
					Severity: protocol.SeverityError,
					Source:   diagnosticSource,
					Message:  fmt.Sprintf("HolyC analyzer error (diagnostics may be incomplete): %v", r),
				}},
			}
		}
	}()

	prog, err := frontend(text, path, triple)
	if err != nil {
		return Result{OK: false, Diagnostics: diagnosticsFor(err, m)}
	}
	return Result{
		OK:          true,
		Diagnostics: []protocol.Diagnostic{},
		Symbols:     documentSymbols(prog, m),
		Index:       buildIndex(prog),
	}
}

// frontend drives the compiler front-end over text. It mirrors the compiler driver
// (cmd/hcc) but reads from memory and stops at the type-checked, laid-out AST —
// hcc.Parse already injects the prelude and the #exe evaluator.
func frontend(text, path, triple string) (*ast.Program, error) {
	lex, err := token.NewLexer(strings.NewReader(text))
	if err != nil {
		return nil, err
	}
	pp, err := token.NewPreprocessor(lex)
	if err != nil {
		return nil, err
	}
	pp = pp.WithTarget(triple)
	if dir := filepath.Dir(path); path != "" && dir != "" {
		pp = pp.WithBaseDir(dir)
	}
	return hcc.Parse(pp)
}

// diagnosticsFor converts a front-end error into one or more diagnostics. Each
// front-end layer reports a positioned error type that bubbles up unchanged, so a
// type switch (via errors.As, to be robust to wrapping) recovers the position. The
// sema pass accumulates every type error into a single value, so one parse can
// yield many diagnostics.
func diagnosticsFor(err error, m *Mapper) []protocol.Diagnostic {
	var lexErr *token.LexError
	var ppErr *token.PreprocessError
	var parseErr *hcc.ParseError
	var semaErr *ast.SemaError
	var layoutErr *ast.LayoutError

	switch {
	case errors.As(err, &semaErr):
		out := make([]protocol.Diagnostic, 0, len(semaErr.Errors))
		for _, it := range semaErr.Errors {
			out = append(out, m.diagnostic(it.Pos, it.Message))
		}
		if len(out) == 0 {
			out = append(out, m.diagnostic(source.Pos{}, err.Error()))
		}
		return out
	case errors.As(err, &lexErr):
		return []protocol.Diagnostic{m.diagnostic(lexErr.Pos, lexErr.Message)}
	case errors.As(err, &ppErr):
		return []protocol.Diagnostic{m.diagnostic(ppErr.Pos, ppErr.Message)}
	case errors.As(err, &parseErr):
		return []protocol.Diagnostic{m.diagnostic(parseErr.Pos, parseErr.Message)}
	case errors.As(err, &layoutErr):
		return []protocol.Diagnostic{m.diagnostic(layoutErr.Pos, layoutErr.Message)}
	default:
		// An I/O error or anything without a position: anchor it at the top.
		return []protocol.Diagnostic{m.diagnostic(source.Pos{}, err.Error())}
	}
}

// diagnostic builds an error diagnostic anchored at pos, underlining the word there.
func (m *Mapper) diagnostic(pos source.Pos, message string) protocol.Diagnostic {
	rng := m.WordRange(m.offsetOf(pos))
	return protocol.Diagnostic{
		Range:    rng,
		Severity: protocol.SeverityError,
		Source:   diagnosticSource,
		Message:  message,
	}
}
