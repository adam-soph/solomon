// The HolyC preprocessor.
//
// A Preprocessor wraps a *Lexer and is itself a token source (it has Next, so the
// parser reads from it directly). It slots between the lexer and the parser and
// never materialises the whole token list. As tokens flow through it:
//
//   - #define / #undef build and tear down a macro table. HolyC has only
//     object-like macros (no function-like macros); they are expanded inline,
//     with a hide-set guarding against runaway self-reference.
//   - #include "file" reads the file and pushes it onto a source stack, so its
//     tokens splice in where the directive appeared. The path resolves relative to
//     the including file's directory; a `::`-prefixed path (TempleOS-style) searches
//     the current directory and each ancestor. Cycles and runaway nesting are
//     rejected.
//   - #exe { ... } runs the block as HolyC at compile time (via the evaluator set
//     with WithExe) and splices its stdout back in where the directive appeared —
//     TempleOS-style compile-time code generation.
//
// Directives run to the end of their line. The lexer discards newlines, but every
// token carries Span.Pos.Line, so the preprocessor finds line boundaries from
// token positions — no newline tokens needed.
//
// HolyC has no C-style conditional compilation: #ifdef / #ifndef / #if / #elif /
// #else / #endif are rejected (use #exe{} for compile-time code selection).

package token

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/adam-soph/solomon/hcc/source"
	"github.com/adam-soph/solomon/hcc/target"
)

// maxIncludeDepth is a hard cap on #include nesting, a backstop beyond the cycle
// guard.
const maxIncludeDepth = 64

// PreprocessError is the error type for the preprocessing pass (macro expansion
// and #include handling). Like LexError and ParseError it
// carries a source position; because the parser bubbles errors up unchanged, a
// caller can type-test (errors.As) to tell a preprocessor failure apart from a
// lexer or parser one. Errors raised by the underlying lexer keep their *LexError
// type and pass through the preprocessor untouched.
type PreprocessError struct {
	Message string
	Pos     source.Pos
}

func (e *PreprocessError) Error() string {
	return fmt.Sprintf("preprocessor error at %s: %s", e.Pos, e.Message)
}

// Define is a compiler-predefined object-like macro: NAME expands to the integer
// Value (or 1 when Value is not a decimal integer). Used to seed platform macros.
type Define struct {
	Name  string
	Value string
}

// macro is one entry in the macro table. HolyC has only object-like macros, so a
// macro is just its replacement body.
type macro struct {
	body []Token
}

// ppTok is a token paired with the set of macro names that must not be
// re-expanded within it. This is the classic preprocessor "hide set".
type ppTok struct {
	tok  Token
	hide map[string]struct{}
}

// includeFrame is one open #include'd file on the source stack.
type includeFrame struct {
	lexer  *Lexer // lexer streaming the included file's tokens
	resume *Token // token read past the #include line in the parent, re-queued on exhaustion
	dir    string // this file's directory, for its own relative #includes
	path   string // canonical path, for cycle detection
	// fsys is the filesystem this frame's source and its relative #includes resolve
	// against: the embedded prelude FS for prelude frames, nil for ordinary disk
	// frames. It is inherited by every file the frame #includes.
	fsys   fs.FS
	fileID int // index into Preprocessor.files, stamped onto this frame's tokens
}

// Preprocessor wraps a *Lexer, applying directives and macro expansion as tokens are
// pulled. Build one with NewPreprocessor and the With*/InjectBuiltin chain, then pass
// it to the parser; after parsing, read SourceFiles for the Program's file table.
type Preprocessor struct {
	inner *Lexer
	// lookahead is a one-token push-back for the inner stream. A directive
	// sometimes reads one token past its line and parks it here.
	lookahead *Token
	// pending holds buffered, expanded tokens awaiting output, nearest first.
	pending  []ppTok
	macros   map[string]macro
	baseDir  string
	tgt      target.Target // target this front end is seeded for
	includes []includeFrame
	// files is the append-only table of every source file seen, indexed by
	// Span.File; entry 0 is the base/top-level source. It never shrinks, so ids
	// stay valid for the whole parse.
	files []source.Fileinfo
	// exeEval runs a #exe block's source at compile time and returns its stdout,
	// which is spliced back into the token stream. It is nil unless set by the
	// front-end (WithExe): running a block needs the full compile+interpret pipeline,
	// which lives above this package. A nil evaluator makes #exe an error.
	exeEval  func(string) (string, error)
	exeCount int // numbers #exe-generated frames so each gets a unique path
}

// NewPreprocessor builds a preprocessor over inner, resolving relative
// #include "..." paths against "." until WithBaseDir is called. The error return
// is reserved for setup failures so callers can adopt the fallible pattern now;
// construction does not fail today.
func NewPreprocessor(inner *Lexer) (*Preprocessor, error) {
	p := &Preprocessor{
		inner:   inner,
		macros:  map[string]macro{},
		baseDir: ".",
	}
	p.setBaseInfo()
	return p, nil
}

// WithBaseDir resolves relative #include "..." paths against dir, the directory of
// the top-level source. It also fixes file 0's directory for privacy purposes.
func (p *Preprocessor) WithBaseDir(dir string) *Preprocessor {
	p.baseDir = dir
	p.setBaseInfo()
	return p
}

// WithDefines seeds compiler-predefined object-like macros, each expanding to its
// integer value (or 1 for a non-numeric value). They go straight into the macro
// table, so they are in effect from the very first token; a program may #undef or
// redefine them.
func (p *Preprocessor) WithDefines(defs []Define) *Preprocessor {
	for _, d := range defs {
		n, err := strconv.ParseInt(d.Value, 10, 64)
		if err != nil {
			n = 1
		}
		p.macros[d.Name] = macro{body: []Token{MakeIntToken(n, source.Span{})}}
	}
	return p
}

// WithTarget seeds the predefined target macros for tgt (_WIN32/__linux__/…) and
// remembers the target. Records and seeds together so the two can't drift.
func (p *Preprocessor) WithTarget(tgt target.Target) *Preprocessor {
	p.tgt = tgt
	return p.WithDefines(targetMacros(tgt))
}

// WithExe sets the evaluator that runs a #exe block's source at compile time and
// returns its stdout. The front-end supplies one that compiles and interprets the
// block (lex → preprocess → parse → lower → run). Without it, #exe is an error.
func (p *Preprocessor) WithExe(eval func(string) (string, error)) *Preprocessor {
	p.exeEval = eval
	return p
}

// InjectBuiltin injects the implicit prelude ahead of the base source, so its
// definitions are in scope without an explicit #include. fsys is the embedded
// filesystem holding the prelude and root is its boot file (an #include list, e.g.
// "Lib.HC"); the prelude's own #includes resolve against fsys. It is pushed as
// the first frame on the include stack, so its tokens come first.
func (p *Preprocessor) InjectBuiltin(fsys fs.FS, root string) *Preprocessor {
	fileID := len(p.files)
	p.files = append(p.files, fileInfoForFS(root))
	contents, _ := fs.ReadFile(fsys, root)
	lex, _ := NewLexer(bytes.NewReader(contents))
	p.includes = append(p.includes, includeFrame{
		lexer:  lex,
		dir:    path.Dir(root),
		path:   "fs:" + root,
		fsys:   fsys,
		fileID: fileID,
	})
	return p
}

// setBaseInfo (re)computes file 0, the base/top-level source. Its privacy comes
// from baseDir; the source string has no filename, so it gets directory-based
// privacy only. Canonicalised so its directory components line up with the
// canonical paths of #include'd files.
func (p *Preprocessor) setBaseInfo() {
	canon := p.baseDir
	if c, err := canonicalizeExisting(p.baseDir); err == nil {
		canon = c
	}
	baseInfo := source.MakeFileInfo(dirComponents(canon), "")
	if len(p.files) == 0 {
		p.files = []source.Fileinfo{baseInfo}
	} else {
		p.files[0] = baseInfo
	}
}

// Next produces the next fully-expanded, directive-processed token. It is the only
// method the parser needs to pull tokens.
func (p *Preprocessor) Next() (Token, error) { return p.nextExpanded() }

// SourceFiles returns the table of source files seen, indexed by Span.File; entry
// 0 is the base source. Read after parsing to fill Program.Files.
func (p *Preprocessor) SourceFiles() []source.Fileinfo {
	out := make([]source.Fileinfo, len(p.files))
	copy(out, p.files)
	return out
}

// pperr builds a positioned preprocessor error.
func pperr(pos source.Pos, msg string) error {
	return &PreprocessError{Message: msg, Pos: pos}
}

// inner_next-equivalent: pull the next raw token, from the innermost open
// #include first, then the base source. Each frame stamps its file id onto the
// tokens it emits; the base source keeps file 0.
func (p *Preprocessor) innerNext() (Token, error) {
	if p.lookahead != nil {
		t := *p.lookahead
		p.lookahead = nil
		return t, nil
	}
	if n := len(p.includes); n > 0 {
		fileID := p.includes[n-1].fileID
		t, err := p.includes[n-1].lexer.Next()
		if err != nil {
			return Token{}, err
		}
		t.Span.File = fileID
		return t, nil
	}
	return p.inner.Next()
}

// ---- layer A: directives, no macro expansion ----

// pull returns the next token, handling directives. Macro names come through
// unexpanded.
func (p *Preprocessor) pull() (Token, error) {
	for {
		t, err := p.innerNext()
		if err != nil {
			return Token{}, err
		}
		switch t.Kind {
		case TokenKindEof:
			// An included file ended. Pop its frame and resume the parent stream.
			if n := len(p.includes); n > 0 {
				frame := p.includes[n-1]
				p.includes = p.includes[:n-1]
				p.lookahead = frame.resume
				continue
			}
			return t, nil
		case TokenKindHash:
			if err := p.directive(t); err != nil {
				return Token{}, err
			}
		default:
			return t, nil
		}
	}
}

// directive handles a directive line introduced by hash.
func (p *Preprocessor) directive(hash Token) error {
	line := hash.Span.Pos.Line
	// #exe { ... } is special: its block spans lines and braces, so it reads its
	// own brace-balanced body rather than the line-based collection below.
	first, err := p.innerNext()
	if err != nil {
		return err
	}
	sameLine := first.Kind != TokenKindEof && first.Span.Pos.Line == line
	if sameLine && first.Kind == TokenKindIdent && first.Str == "exe" {
		return p.doExe(hash.Span.Pos)
	}
	var toks []Token
	if sameLine {
		toks = append(toks, first)
	} else {
		f := first
		p.lookahead = &f // belongs to the next line (or Eof)
	}
	for {
		t, err := p.innerNext()
		if err != nil {
			return err
		}
		if t.Kind == TokenKindEof || t.Span.Pos.Line != line {
			tt := t
			p.lookahead = &tt // belongs to the next line
			break
		}
		toks = append(toks, t)
	}
	if len(toks) == 0 {
		return nil // a lone `#`
	}

	name := directiveName(toks[0])
	switch name {
	// HolyC has no C-style conditional compilation; compile-time code selection is
	// done with #exe{}. These directives are rejected rather than silently ignored.
	case "ifdef", "ifndef", "if", "elif", "else", "endif":
		return pperr(hash.Span.Pos, fmt.Sprintf("#%s is not supported; HolyC uses #exe{} for compile-time code generation", name))
	case "define":
		return p.doDefine(toks)
	case "undef":
		return p.doUndef(toks)
	case "include":
		return p.doInclude(toks)
	default:
		return nil // unknown directive, e.g. #help_index: drop it
	}
}

// doExe runs a #exe { ... } block as HolyC at compile time and splices its stdout
// back into the token stream — TempleOS-style compile-time code generation. The
// brace-balanced body is collected as raw tokens, rendered back to source, run via
// the evaluator (set with WithExe), and the generated text is pushed as a source
// frame so it streams in exactly where #exe appeared. The block's own #defines /
// #includes are processed by that fresh compile, not the enclosing one.
func (p *Preprocessor) doExe(pos source.Pos) error {
	open, err := p.innerNext()
	if err != nil {
		return err
	}
	if open.Kind != TokenKindLBrace {
		return pperr(open.Span.Pos, "#exe must be followed by `{`")
	}
	// Collect the body up to the matching `}` (strings/chars are single tokens, so
	// brace counting over tokens is safe); the matching `}` itself is not included.
	var body []Token
	depth := 1
	for {
		t, err := p.innerNext()
		if err != nil {
			return err
		}
		if t.Kind == TokenKindEof {
			return pperr(pos, "unterminated #exe block (missing `}`)")
		}
		if t.Kind == TokenKindLBrace {
			depth++
		}
		if t.Kind == TokenKindRBrace {
			depth--
			if depth == 0 {
				break
			}
		}
		body = append(body, t)
	}
	if p.exeEval == nil {
		return pperr(pos, "#exe is not supported here (no compile-time evaluator)")
	}
	// Prepend the macros in scope at the directive (as #define lines) so the block
	// sees the same object-like and target macros; its own #defines layer on top in
	// the fresh compile and stay block-local.
	out, err := p.exeEval(p.renderMacros() + renderTokens(body))
	if err != nil {
		return pperr(pos, fmt.Sprintf("#exe block failed: %v", err))
	}
	p.exeCount++
	return p.pushExeFrame(fmt.Sprintf("<exe#%d>", p.exeCount), out, pos)
}

// pushExeFrame splices #exe-generated source onto the source stack as a frame that
// reuses the enclosing file's id, so the generated declarations are same-file as the
// surrounding source (file-scoped visibility), resuming the parent once exhausted.
func (p *Preprocessor) pushExeFrame(path, contents string, pos source.Pos) error {
	for _, f := range p.includes {
		if f.path == path {
			return pperr(pos, fmt.Sprintf("recursive #exe of %s", path))
		}
	}
	if len(p.includes) >= maxIncludeDepth {
		return pperr(pos, "#exe nested too deeply")
	}
	fileID := 0
	if n := len(p.includes); n > 0 {
		fileID = p.includes[n-1].fileID
	}
	resume := p.lookahead
	p.lookahead = nil
	lex, err := NewLexer(strings.NewReader(contents))
	if err != nil {
		return pperr(pos, fmt.Sprintf("#exe output is not lexable: %v", err))
	}
	p.includes = append(p.includes, includeFrame{
		lexer:  lex,
		resume: resume,
		dir:    p.baseDir,
		path:   path,
		fileID: fileID,
	})
	return nil
}

// renderTokens reconstructs source text from a token slice (for re-compiling a #exe
// body). Newlines are preserved (line-oriented directives must not be flattened);
// same-line tokens are space-separated.
func renderTokens(toks []Token) string {
	var b strings.Builder
	prevLine := -1
	for _, t := range toks {
		if prevLine >= 0 {
			if int(t.Span.Pos.Line) != prevLine {
				b.WriteByte('\n')
			} else {
				b.WriteByte(' ')
			}
		}
		renderKind(t, &b)
		prevLine = int(t.Span.Pos.Line)
	}
	return b.String()
}

// renderKind writes a single token's source spelling. Literals and names are
// reconstructed; operators and punctuation render as their symbol.
func renderKind(t Token, b *strings.Builder) {
	switch t.Kind {
	case TokenKindInt:
		b.WriteString(strconv.FormatInt(t.Int, 10))
	case TokenKindChar:
		b.WriteString(strconv.FormatInt(t.Int, 10)) // a char constant renders as its int value
	case TokenKindFloat:
		b.WriteString(renderFloat(t.Float))
	case TokenKindStr:
		renderString(t.Str, b)
	case TokenKindIdent:
		b.WriteString(t.Str)
	case TokenKindKeyword:
		b.WriteString(t.Keyword.String())
	default:
		b.WriteString(t.Kind.String()) // operators/punctuation: their source symbol
	}
}

// renderFloat formats f so it round-trips and is guaranteed to re-lex as a float
// (not an integer) by ensuring a '.' or exponent is present.
func renderFloat(f float64) string {
	s := strconv.FormatFloat(f, 'g', -1, 64)
	if !strings.ContainsAny(s, ".eEnN") {
		s += ".0"
	}
	return s
}

// renderString writes s as a quoted, escaped string literal.
func renderString(s string, b *strings.Builder) {
	b.WriteByte('"')
	for _, c := range s {
		switch c {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '\t':
			b.WriteString(`\t`)
		case '\r':
			b.WriteString(`\r`)
		case 0:
			b.WriteString(`\0`)
		default:
			b.WriteRune(c)
		}
	}
	b.WriteByte('"')
}

// renderMacros renders the currently-active macros as #define lines, so an #exe
// block compiles with the same object-like (and target) macros that are in scope at
// the directive. Names are sorted for a deterministic result; #define bodies are
// not expanded, so order among them does not matter.
func (p *Preprocessor) renderMacros() string {
	if len(p.macros) == 0 {
		return ""
	}
	names := make([]string, 0, len(p.macros))
	for n := range p.macros {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, name := range names {
		m := p.macros[name]
		b.WriteString("#define ")
		b.WriteString(name)
		if len(m.body) > 0 {
			b.WriteByte(' ')
			renderBodyInline(m.body, &b)
		}
		b.WriteByte('\n')
	}
	return b.String()
}

// renderBodyInline renders macro-body tokens space-separated on a single line (a
// #define body must stay on one line).
func renderBodyInline(toks []Token, b *strings.Builder) {
	for i, t := range toks {
		if i > 0 {
			b.WriteByte(' ')
		}
		renderKind(t, b)
	}
}

func (p *Preprocessor) doDefine(toks []Token) error {
	if len(toks) < 2 {
		return pperr(toks[0].Span.Pos, "#define is missing a macro name")
	}
	if toks[1].Kind != TokenKindIdent {
		return pperr(toks[1].Span.Pos, "macro name must be an identifier")
	}
	name := toks[1].Str
	// HolyC has only object-like #define (no function-like macros), so everything
	// after the name is the replacement body — `#define F(x) x+1` defines F as the
	// token sequence `(x) x+1`.
	p.macros[name] = macro{body: cloneTokens(toks[2:])}
	return nil
}

func (p *Preprocessor) doUndef(toks []Token) error {
	if len(toks) < 2 || toks[1].Kind != TokenKindIdent {
		return pperr(toks[0].Span.Pos, "#undef is missing a macro name")
	}
	delete(p.macros, toks[1].Str)
	return nil
}

// doInclude resolves and opens an include directive: read the file and push it
// onto the source stack so its tokens stream in next. A plain "path" resolves
// relative to the including file's directory; a "::"-prefixed path searches the
// current directory and each ancestor (TempleOS upward search). Cycles and runaway
// nesting are rejected.
func (p *Preprocessor) doInclude(toks []Token) error {
	pos := toks[0].Span.Pos
	if len(toks) < 2 || toks[1].Kind != TokenKindStr {
		return pperr(pos, `#include expects a "path"`)
	}
	pathStr := toks[1].Str
	curDir := p.baseDir
	var fsys fs.FS
	if n := len(p.includes); n > 0 {
		curDir = p.includes[n-1].dir
		fsys = p.includes[n-1].fsys
	}
	display := fmt.Sprintf("%q", pathStr)
	if rest, up := strings.CutPrefix(pathStr, "::"); up {
		return p.includeUpward(strings.TrimPrefix(rest, "/"), curDir, fsys, display, pos)
	}
	if fsys != nil {
		// The prelude (and anything it #includes) lives in an embedded filesystem;
		// resolve there with forward-slash paths, never touching the host disk.
		return p.openIncludeFS(fsys, path.Join(curDir, pathStr), display, pos)
	}
	canon, err := canonicalizeExisting(filepath.Join(curDir, pathStr))
	if err != nil {
		return pperr(pos, fmt.Sprintf("cannot open #include %s: %v", display, err))
	}
	return p.openInclude(canon, display, pos, fileInfoForDisk(canon))
}

// includeUpward resolves a "::"-prefixed include (TempleOS upward search): it tries
// suffix in curDir, then in each ancestor directory, taking the first that exists.
func (p *Preprocessor) includeUpward(suffix, curDir string, fsys fs.FS, display string, pos source.Pos) error {
	if fsys != nil {
		for dir := path.Clean(curDir); ; {
			if cand := path.Join(dir, suffix); statFS(fsys, cand) {
				return p.openIncludeFS(fsys, cand, display, pos)
			}
			parent := path.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
		return pperr(pos, fmt.Sprintf("cannot find #include %s by upward search", display))
	}
	dir, err := filepath.Abs(curDir)
	if err != nil {
		dir = curDir
	}
	for {
		if canon, err := canonicalizeExisting(filepath.Join(dir, suffix)); err == nil {
			return p.openInclude(canon, display, pos, fileInfoForDisk(canon))
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return pperr(pos, fmt.Sprintf("cannot find #include %s by upward search", display))
}

// statFS reports whether name exists in fsys.
func statFS(fsys fs.FS, name string) bool {
	_, err := fs.Stat(fsys, name)
	return err == nil
}

// openInclude reads an already-resolved canonical include path and pushes it onto
// the source stack, after the cycle and depth checks. display is the original
// spelling, used in error messages.
func (p *Preprocessor) openInclude(canon, display string, pos source.Pos, info source.Fileinfo) error {
	contents, err := os.ReadFile(canon)
	if err != nil {
		return pperr(pos, fmt.Sprintf("cannot read #include %s: %v", display, err))
	}
	return p.pushFrame(canon, filepath.Dir(canon), contents, display, pos, info, nil)
}

// openIncludeFS reads an include resolved within an embedded filesystem (the
// prelude) and pushes it onto the source stack. fsPath is the cleaned forward-slash
// path within fsys, which the new frame inherits for its own relative #includes.
func (p *Preprocessor) openIncludeFS(fsys fs.FS, fsPath, display string, pos source.Pos) error {
	contents, err := fs.ReadFile(fsys, fsPath)
	if err != nil {
		return pperr(pos, fmt.Sprintf("cannot read #include %s: %v", display, err))
	}
	return p.pushFrame("fs:"+fsPath, path.Dir(fsPath), contents, display, pos, fileInfoForFS(fsPath), fsys)
}

// pushFrame pushes an include source onto the source stack, after the cycle and
// depth checks. path identifies the frame for the cycle check; dir is the base for
// that file's relative includes.
func (p *Preprocessor) pushFrame(path, dir string, contents []byte, display string, pos source.Pos, info source.Fileinfo, fsys fs.FS) error {
	for _, f := range p.includes {
		if f.path == path {
			return pperr(pos, fmt.Sprintf("recursive #include of %s", display))
		}
	}
	if len(p.includes) >= maxIncludeDepth {
		return pperr(pos, "#include nested too deeply")
	}
	// The token already read past the #include line resumes the parent once the
	// included file is exhausted.
	resume := p.lookahead
	p.lookahead = nil
	// Register this file; its id is stamped onto the frame's tokens and the table
	// never shrinks, so ids stay valid for the whole parse.
	fileID := len(p.files)
	lex, err := NewLexer(bytes.NewReader(contents))
	if err != nil {
		return pperr(pos, fmt.Sprintf("cannot read #include %s: %v", display, err))
	}
	p.files = append(p.files, info)
	p.includes = append(p.includes, includeFrame{
		lexer:  lex,
		resume: resume,
		dir:    dir,
		path:   path,
		fsys:   fsys,
		fileID: fileID,
	})
	return nil
}

// ---- layer B: macro expansion ----

func (p *Preprocessor) ensurePending() error {
	if len(p.pending) == 0 {
		t, err := p.pull()
		if err != nil {
			return err
		}
		p.pending = append(p.pending, ppTok{tok: t, hide: map[string]struct{}{}})
	}
	return nil
}

func (p *Preprocessor) take() (ppTok, error) {
	if err := p.ensurePending(); err != nil {
		return ppTok{}, err
	}
	pt := p.pending[0]
	p.pending = p.pending[1:]
	return pt, nil
}

func (p *Preprocessor) peekKind() (TokenKind, error) {
	if err := p.ensurePending(); err != nil {
		return 0, err
	}
	return p.pending[0].tok.Kind, nil
}

// nextExpanded returns the fully-expanded next token.
func (p *Preprocessor) nextExpanded() (Token, error) {
	for {
		pt, err := p.take()
		if err != nil {
			return Token{}, err
		}
		if pt.tok.Kind == TokenKindIdent {
			name := pt.tok.Str
			if _, hidden := pt.hide[name]; !hidden {
				if m, ok := p.macros[name]; ok {
					p.expandIntoPending(m.body, name, pt.hide)
					continue
				}
			}
		}
		return pt.tok, nil
	}
}

// expandIntoPending pushes replacement tokens to the front of the pending queue,
// each carrying the current hide-set plus mac so mac is not re-expanded.
func (p *Preprocessor) expandIntoPending(body []Token, mac string, baseHide map[string]struct{}) {
	prependWithHide(&p.pending, body, mac, baseHide)
}

// ---- free helpers ----

// prependWithHide pushes replacement tokens to the front of a pending deque, each
// carrying baseHide plus mac so mac is not re-expanded within its own expansion.
// Shared by the main expander (over pending) and the per-argument pre-expander.
func prependWithHide(queue *[]ppTok, body []Token, mac string, baseHide map[string]struct{}) {
	pts := make([]ppTok, len(body))
	for i, tok := range body {
		h := cloneHide(baseHide)
		h[mac] = struct{}{}
		pts[i] = ppTok{tok: tok, hide: h}
	}
	*queue = append(pts, *queue...)
}

func cloneHide(h map[string]struct{}) map[string]struct{} {
	n := make(map[string]struct{}, len(h)+1)
	for k := range h {
		n[k] = struct{}{}
	}
	return n
}

func cloneTokens(toks []Token) []Token {
	if len(toks) == 0 {
		return nil
	}
	out := make([]Token, len(toks))
	copy(out, toks)
	return out
}

// directiveName returns the directive keyword after `#`, or "" if toks[0] is not a
// directive name. Most directive names lex as identifiers; `if` and `else` are
// keywords, so they are mapped back here.
func directiveName(tok Token) string {
	switch tok.Kind {
	case TokenKindIdent:
		return tok.Str
	case TokenKindKeyword:
		switch tok.Keyword {
		case KeywordElse:
			return "else"
		case KeywordIf:
			return "if"
		}
	}
	return ""
}

// canonicalizeExisting resolves path to an absolute, symlink-free path, erroring if
// it does not exist — the include resolver uses that error to detect a missing file.
func canonicalizeExisting(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	return resolved, nil
}

// dirComponents returns the meaningful path components of a directory (skipping the
// root, `.`, and `..`), giving each source file a directory for `_`-privacy.
func dirComponents(dir string) []string {
	var out []string
	for _, part := range strings.Split(filepath.ToSlash(dir), "/") {
		if part == "" || part == "." || part == ".." {
			continue
		}
		out = append(out, part)
	}
	return out
}

// fileInfoForDisk builds the Fileinfo of a file on disk, from its parent directory
// and its own filename.
func fileInfoForDisk(file string) source.Fileinfo {
	return source.MakeFileInfo(dirComponents(filepath.Dir(file)), filepath.Base(file))
}

// fileInfoForFS builds the Fileinfo of a file in an embedded filesystem, from its
// forward-slash path: the directory components (for `_`-privacy) and the base name.
func fileInfoForFS(fsPath string) source.Fileinfo {
	return source.MakeFileInfo(dirComponents(path.Dir(fsPath)), path.Base(fsPath))
}

// targetMacros returns the predefined platform object-like macros for a target
// (each expands to 1), available for compile-time use via #exe{}. __HCC__ is always
// defined; the arch/OS macros follow the target's Arch and OS.
func targetMacros(tgt target.Target) []Define {
	m := []Define{{Name: "__HCC__", Value: "1"}}
	switch tgt.Arch {
	case target.ArchitectureX86_64:
		m = append(m, Define{Name: "__x86_64__", Value: "1"})
	case target.ArchitectureARM64:
		m = append(m, Define{Name: "__aarch64__", Value: "1"})
	}
	switch tgt.OS {
	case target.OperationSystemDarwin:
		m = append(m, Define{Name: "__APPLE__", Value: "1"}, Define{Name: "__MACH__", Value: "1"}, Define{Name: "__unix__", Value: "1"})
	case target.OperationSystemLinux:
		m = append(m, Define{Name: "__linux__", Value: "1"}, Define{Name: "__unix__", Value: "1"})
	case target.OperationSystemWindows:
		m = append(m, Define{Name: "_WIN32", Value: "1"}, Define{Name: "_WIN64", Value: "1"})
	}
	return m
}
