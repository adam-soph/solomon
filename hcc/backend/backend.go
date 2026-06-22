// Package backend is the code-generation front door: it routes a lowered
// ir.Program to the right architecture code generator and OS image writer for a
// target, producing a finished executable on disk. It consumes the same
// ir.Program the oracle interprets, so a backend is the oracle's peer and
// conformance target.
//
// The two target axes are kept orthogonal so they can grow independently:
// architecture (arm64 today; x86_64 later) selects the instruction encoder, and
// OS (darwin today; linux later) selects the image format. Nothing here invokes
// an external assembler, linker, or toolchain.
package backend

import (
	"fmt"
	"path/filepath"

	"github.com/adam-soph/solomon/hcc/backend/arch/arm64"
	"github.com/adam-soph/solomon/hcc/backend/macho"
	"github.com/adam-soph/solomon/hcc/ir"
	"github.com/adam-soph/solomon/hcc/target"
)

// Build compiles p for t and writes an executable to outPath (mode 0755).
func Build(p *ir.Program, t target.Target, outPath string) error {
	ident := filepath.Base(outPath)
	switch {
	case t.Arch == target.ArchitectureARM64 && t.OS == target.OperationSystemDarwin:
		img, err := arm64.Compile(p, ident)
		if err != nil {
			return err
		}
		return macho.WriteFile(img, outPath)
	default:
		return fmt.Errorf("backend: unsupported target %s (only arm64-apple-darwin is implemented)", t)
	}
}
