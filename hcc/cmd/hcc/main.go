// Command hcc is the HolyC compiler driver: it runs the front end (lex →
// preprocess → Parse → Lower) to produce SSA IR, then hands that IR to a
// self-contained code-generation backend that writes a finished native
// executable. No external assembler, linker, or toolchain is involved.
//
// Usage:
//
//	hcc [-target <triple>] [-o <out>] <input.HC>
//
// The default target is arm64-apple-darwin.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	hcc "github.com/adam-soph/solomon/hcc"
	"github.com/adam-soph/solomon/hcc/target"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "hcc:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	triple := "arm64-apple-darwin"
	out := ""
	var inputs []string

	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-target":
			i++
			if i >= len(args) {
				return fmt.Errorf("-target needs an argument")
			}
			triple = args[i]
		case strings.HasPrefix(a, "-target="):
			triple = strings.TrimPrefix(a, "-target=")
		case a == "-o":
			i++
			if i >= len(args) {
				return fmt.Errorf("-o needs an argument")
			}
			out = args[i]
		case strings.HasPrefix(a, "-o="):
			out = strings.TrimPrefix(a, "-o=")
		case strings.HasPrefix(a, "-"):
			return fmt.Errorf("unknown flag %q", a)
		default:
			inputs = append(inputs, a)
		}
	}

	if len(inputs) != 1 {
		return fmt.Errorf("expected exactly one input file, got %d", len(inputs))
	}
	in := inputs[0]
	if out == "" {
		out = strings.TrimSuffix(filepath.Base(in), filepath.Ext(in))
		if out == "" {
			out = "a.out"
		}
	}

	var tgt target.Target
	if err := tgt.ScanString(triple); err != nil {
		return err
	}

	f, err := os.Open(in)
	if err != nil {
		return err
	}
	defer f.Close()

	return hcc.Compile(f, hcc.CompileOptions{Target: tgt, OutputPath: out})
}
