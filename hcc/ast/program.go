package ast

import "github.com/adam-soph/solomon/hcc/source"

// Program is a whole translation unit. HolyC is script-like: the top level is a
// sequence of statements, which may include function and class definitions.
type Program struct {
	Items Stmts
	// Files lists the source files seen during parsing, indexed by Span.File.
	// Each entry carries the file's directory, which sema uses for directory
	// privacy checks. Provenance metadata: not part of structural equality.
	Files []source.Fileinfo
	// Layouts is the computed in-memory layout of every class/union, filled in by
	// the layout pass (Layout). It is nil until that pass runs; lowering
	// and the backends read aggregate sizes and field offsets from it.
	Layouts *Layouts
}

// CallsAny reports whether the program contains a call to any function named in
// names. The native backends use this to decide whether to emit
// command-line-argument capture in the program entry, so a program that never
// references argc/argv is byte-for-byte unaffected by the feature.
func (p *Program) CallsAny(names []string) bool {
	return p.Items.calls(names)
}

// UsesIdent reports whether the program references any of names as a bare
// identifier (anywhere, including inside function bodies).
func (p *Program) UsesIdent(names []string) bool {
	return p.Items.usesIdent(names)
}

// HasExceptions reports whether the program contains any try/throw. The backends
// use this (with a reference to Fs) to decide whether to set up the
// KTask/exception machinery.
func (p *Program) HasExceptions() bool {
	return p.Items.hasExceptions()
}

// UsesCommandLine reports whether names (argc/argv) are referenced at top-level
// scope, where they are the command line. Inside any function they are the
// varargs (variadic) or undeclared (non-variadic), never the command line — so
// function bodies are skipped. This gates command-line capture, so a program
// that only uses them as varargs (e.g. any printf caller) does not drag it in.
func (p *Program) UsesCommandLine(names []string) bool {
	for _, s := range p.Items {
		if _, isFunc := s.Kind.(*FuncDef); isFunc {
			continue
		}
		if s.usesIdent(names) {
			return true
		}
	}
	return false
}

// GlobalUsedInFunctions reports whether any function references the global name
// without declaring its own parameter or local of that name (which would shadow
// the global). Top-level code is excluded. Lowering uses this to learn that a
// top-level scalar is touched only by top-level code, so it can be promoted to an
// @entry SSA local instead of a global; the shadow check is what lets a top-level
// counter named i/k promote despite a stdlib function having its own local i/k.
func (p *Program) GlobalUsedInFunctions(name string) bool {
	only := []string{name}
	for _, item := range p.Items {
		f, ok := item.Kind.(*FuncDef)
		if !ok {
			continue
		}
		if f.Body.usesIdent(only) && !f.Declares(name) {
			return true
		}
	}
	return false
}
