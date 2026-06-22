<div align="center">

# Solomon

### A HolyC toolchain in Go — compiler, language server, and editor support

A from-scratch compiler for **HolyC** whose native backend turns `.HC` source into a
runnable, code-signed **Mach-O executable entirely in Go** — no `clang`, no `as`, no
`ld`, no toolchain of any kind.

![Go](https://img.shields.io/badge/Go-1.26-00ADD8?logo=go&logoColor=white)
![Target](https://img.shields.io/badge/target-arm64--apple--darwin-555)
![External toolchain](https://img.shields.io/badge/external%20toolchain-none-2ea44f)
![License](https://img.shields.io/badge/license-MIT-blue)

</div>

---

## What's in the box

| Module | Path | What it is |
| --- | --- | --- |
| 🛠️ **Compiler** | [`hcc/`](hcc) | The HolyC compiler: front end → SSA IR → a self-contained native backend (and a reference interpreter). |
| 🔌 **Language server** | [`lsp/`](lsp/README.md) | `holyc-lsp` — diagnostics, outline, hover, and completion for any LSP editor, driven by the real compiler front end. |
| ✨ **Editor support** | [`zed/`](zed/README.md) | A [Zed](https://zed.dev) extension: a tuned tree-sitter grammar, highlighting, and the language server wired up. |

The three are separate Go/Rust modules stitched together by the repo's `go.work`.

---

## Quick start

```sh
# Build the compiler driver
cd hcc
go build -o hcc ./cmd/hcc

# Compile a HolyC program straight to a signed native executable
./hcc -o sum sum.HC
./sum
```

A first program — `sum.HC`:

```holyc
I64 Sum(I64 n)
{
  I64 i, s = 0;
  for (i = 1; i <= n; i++)
    s += i;
  return s;
}

Print("sum(1..100) = %d\n", Sum(100));
```

```text
$ ./hcc -o sum sum.HC && ./sum
sum(1..100) = 5050
```

No SDK, no `xcrun`, no linker — `hcc` writes the finished Mach-O and ad-hoc code-signs
it itself, so the binary runs on Apple Silicon out of the box.

---

## How it works

```mermaid
flowchart LR
  src([".HC source"]) --> fe

  subgraph fe [front end]
    direction LR
    lex["lex + preprocess<br/>(resident prelude)"] --> parse["parse → AST"]
    parse --> sema["check + layout"]
    sema --> lower["lower → SSA IR"]
    lower --> opt["optimize<br/>(CSE, LICM, inline, DCE…)"]
  end

  opt --> oracle["reference interpreter<br/>(the oracle)"]
  opt --> be

  subgraph be [arm64 backend]
    direction LR
    isel["select + linear-scan<br/>register allocation"] --> enc["encode AArch64"]
    enc --> obj["Mach-O writer<br/>+ dyld binds + ad-hoc sign"]
  end

  oracle --> out1([stdout])
  obj --> exe([signed executable])
```

The front end lowers HolyC to a typed, SSA-form intermediate representation. **Two
back ends consume that same IR**: a tree-walking interpreter that serves as the
reference implementation, and the native code generator — which is the interpreter's
peer and matches its output byte-for-byte.

---

## The native backend

> The compiler is written in Go and depends on the Go toolchain to *build itself* —
> but the **executables it emits depend on nothing but the OS.** It generates every
> byte of the Mach-O image in pure Go.

What that takes, all implemented from scratch:

- **An AArch64 assembler** — each instruction encoded directly to its 32-bit machine word.
- **A Mach-O executable writer** — mach header, load commands, segments, symbol tables,
  PC-relative relocations resolved in-process (so the output is position-independent).
- **dyld binding** — eager-bound GOT imports against `/usr/lib/libSystem.B.dylib`, the
  one ABI Apple actually guarantees (the same choice Go's own linker makes on macOS).
- **An ad-hoc code signature** — SHA-256 page hashes + `CodeDirectory`, mandatory on
  Apple Silicon, computed with `crypto/sha256`.
- **A global register allocator** — linear scan with a caller/callee-saved split so
  values that span calls survive, and loop-carried values stay in registers.

```text
Mach-O image                  Pipeline (per function)
┌────────────────────┐        ir.Program
│ mach_header_64     │            │  select instructions
│ load commands      │            ▼
├────────────────────┤        linear-scan register allocation
│ __PAGEZERO         │            │
│ __TEXT  (code +    │            ▼
│          cstrings) │        encode → bytes + relocations
│ __DATA  (got +     │            │
│          globals)  │            ▼
│ __LINKEDIT (binds, │        lay out segments, resolve relocations
│   symbols, ad-hoc  │            │
│   signature)       │            ▼
└────────────────────┘        ad-hoc sign → write 0755 executable
```

---

## The HolyC dialect

A **host-targeting** dialect that stays close to Terry Davis's HolyC while running as
an ordinary process. The compiler ships a resident prelude (`hcc/prelude/`) providing
the standard library: `Print`/`StrPrint`, the `Mem` allocator, `Host` I/O
(`File`/`Net`/`Proc`/`Thread`/`Atomic`), reflection (`KClass`), and the task/exception
context (`KTask`).

Supported language features include:

- `U0`–`U64` / `I0`–`I64` / `F64` types, pointers, arrays, `class`/`union` (with
  inheritance and anonymous members)
- **Reflection** — `ClassRep`, `Class`, member metadata, `lastclass`
- **Exceptions** — `try` / `catch` / `throw` over the task context
- `switch` with ranges, `sub_switch`, and auto-numbered cases; function pointers;
  default and skip-able arguments; `lock` blocks
- Floating point, atomics, and (deterministically) synchronous threads

---

## Status & scope

| | |
| --- | --- |
| **Target** | `arm64-apple-darwin` (Apple Silicon). The backend keeps an arch × OS seam for x86_64 / Linux-ELF, not yet built. |
| **Dependencies** | None at runtime beyond the OS. The compiler itself is pure Go, standard library only. |
| **Reference** | The interpreter is the source of truth; the native backend is validated against it byte-for-byte. |

---

## License

[MIT](LICENSE).
