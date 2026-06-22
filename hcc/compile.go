package hcc

import (
	"io"

	"github.com/adam-soph/solomon/hcc/backend"
	"github.com/adam-soph/solomon/hcc/target"
	"github.com/adam-soph/solomon/hcc/token"
)

// CompileOptions configures a compilation.
type CompileOptions struct {
	// Target selects the architecture/OS to emit for.
	Target target.Target
	// OutputPath is where the executable is written (mode 0755).
	OutputPath string
}

// Compile runs the whole pipeline — lex, preprocess (with the resident prelude),
// Parse, Lower — and hands the resulting SSA IR to the code-generation backend,
// which writes a finished native executable to opts.OutputPath. It depends on no
// external assembler, linker, or toolchain.
func Compile(reader io.Reader, opts CompileOptions) error {
	lex, err := token.NewLexer(reader)
	if err != nil {
		return err
	}
	pp, err := token.NewPreprocessor(lex)
	if err != nil {
		return err
	}
	pp = pp.WithTarget(opts.Target)

	prog, err := Parse(pp)
	if err != nil {
		return err
	}
	p, err := Lower(prog)
	if err != nil {
		return err
	}
	return backend.Build(p, opts.Target, opts.OutputPath)
}
