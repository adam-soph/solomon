// The HolyC parser: turns source text into an AST Program.
//
// It is a hand-written recursive-descent parser with precedence climbing for
// expressions. It pulls tokens from the Lexer on demand through a small look-ahead
// buffer, lexing only as far ahead as the grammar needs to decide. Errors are
// returned, never latched: every cursor read and every production returns an error,
// so a syntax error or a lexing/IO failure unwinds the recursion straight back to
// Parse. The parser never panics for a parse error — a panic is a genuine
// bug and a hard failure.
//
// This pass covers the language: functions, variable declarations, classes
// (including anonymous embedded unions/structs and inline instance declarations),
// the full statement and expression grammar, and base/pointer/array/
// function-pointer types.

package hcc

import (
	"fmt"
	"strings"

	"github.com/adam-soph/solomon/hcc/ast"
	"github.com/adam-soph/solomon/hcc/source"
	"github.com/adam-soph/solomon/hcc/token"
)

// maxParseDepth bounds expression/statement/type nesting so pathological input
// fails with a ParseError instead of overflowing the stack.
const maxParseDepth = 256

// maxDeclLookahead bounds how far the declaration-shape probes scan ahead (e.g.
// past a parameter list to decide whether an implicit-return function definition
// follows). Real parameter lists are far shorter; the cap just guards pathological
// input.
const maxDeclLookahead = 8192

// ParseError is the error type for a syntax error in the parse pass. Errors from
// the layers below the parser bubble up unchanged — a *LexError from the lexer, a
// *PreprocessError from the preprocessor, or a raw I/O error from the source Reader
// — so a caller can type-switch (errors.As) on the result to tell which layer
// failed.
type ParseError struct {
	Message string     // description of the failure
	Pos     source.Pos // source position, or the zero value (0:0) when not positional
}

func (e *ParseError) Error() string {
	b := "parse error"
	if e.Pos != (source.Pos{}) {
		b += " at " + e.Pos.String()
	}
	if e.Message != "" {
		b += ": " + e.Message
	}
	return b
}

// parseErr builds a positioned parse error.
func parseErr(pos source.Pos, format string, args ...any) *ParseError {
	return &ParseError{Message: fmt.Sprintf(format, args...), Pos: pos}
}

// parser turns a token stream into an AST Program by recursive descent, pulling
// tokens from a *Preprocessor through a small look-ahead buffer (buf[0] is the
// current token) only as the grammar needs them. prevEnd is the byte offset just
// past the last consumed token, used as the end of node spans.
//
// Build one with newParser and drive it with parse. The Preprocessor's
// SourceFiles gives the file table to copy onto the returned Program.
//
// A syntax error is returned as a *ParseError; errors from the layers below bubble
// up unchanged (a *LexError from the lexer, a *PreprocessError from the
// preprocessor, or a raw I/O error), so the caller can type-test the result to
// tell which layer failed.
type parser struct {
	stream  *token.Preprocessor
	buf     []token.Token
	prevEnd int
	known   map[string]struct{} // names known to be class/union types
	depth   int
	// queued holds statements a single parse step produced in addition to its
	// primary result — used by inline instance declarations (`class Foo {…} a;`),
	// which yield both a ClassDef and a following VarDecl, and by anonymous embedded
	// unions/structs, which yield a synthetic aggregate. The statement-list loops
	// (top level and blocks) drain it after each item.
	queued []*ast.Stmt
	// anonCount names successive anonymous embedded aggregates uniquely.
	anonCount int
}

// drainQueued returns and clears any statements queued by the last parse step.
func (p *parser) drainQueued() []*ast.Stmt {
	if len(p.queued) == 0 {
		return nil
	}
	q := p.queued
	p.queued = nil
	return q
}

// newParser builds a parser that reads tokens from the given preprocessor.
func newParser(pp *token.Preprocessor) *parser {
	return &parser{
		stream: pp,
		known:  map[string]struct{}{},
	}
}

// Parse turns a preprocessor's token stream into a fully-processed ast.Program: it
// injects the always-resident prelude (assembled by prelude/Lib.HC) so its
// constants, KTask, print core and intrinsic prototypes are always in scope,
// parses the stream into a raw AST, synthesizes class-reflection tables when the
// program uses them (SynthReflectMeta), then runs semantic analysis (Check) and
// layout (Layout) — so the result is type-annotated and laid out, ready to hand to
// Lower. The preprocessor's source-file table is copied onto the program as parse
// provenance.
func Parse(pp *token.Preprocessor) (*ast.Program, error) {
	pp.InjectBuiltin(preludeFS, preludeRoot) // the always-resident prelude, assembled by Lib.HC, ahead of the program
	pp.WithExe(runExe)                    // run #exe blocks at compile time
	prog, err := newParser(pp).parse()
	if err != nil {
		return nil, err
	}
	prog.Files = pp.SourceFiles()

	ast.SynthReflectMeta(prog) // synthesize class-reflection tables (if Class/ClassRep used)

	if err := ast.Check(prog); err != nil { // type-check
		return nil, err
	}
	if err := ast.Layout(prog); err != nil { // compute aggregate layouts
		return nil, err
	}
	return prog, nil
}

// runExe compiles and runs a #exe block's source at compile time and returns its
// captured stdout — the text the preprocessor splices back into the surrounding
// token stream. It is the evaluator Parse hands to the preprocessor via WithExe.
// The recursive Parse call gives the block the implicit prelude and its own #exe
// support.
func runExe(src string) (string, error) {
	lex, err := token.NewLexer(strings.NewReader(src))
	if err != nil {
		return "", err
	}
	pp, err := token.NewPreprocessor(lex)
	if err != nil {
		return "", err
	}
	prog, err := Parse(pp)
	if err != nil {
		return "", err
	}
	irp, err := Lower(prog)
	if err != nil {
		return "", err
	}
	out, err := NewOracle(irp).RunProgram()
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// mark captures the start of a node at the current token.
type mark struct {
	start int
	pos   source.Pos
	file  int // source file of the first token, propagated onto the node's span
}

func (p *parser) enterRecursion() error {
	p.depth++
	if p.depth > maxParseDepth {
		return parseErr(p.curPos(), "input nested too deeply")
	}
	return nil
}

// ---- token buffer / look-ahead ----

// ensure lexes forward until the buffer holds more than n tokens, or the stream
// ends. A failure from the token source (a *LexError from the lexer/preprocessor,
// or a raw I/O error) is returned unchanged; it bubbles up through the cursor and
// out of the parse, so the caller can tell which layer it came from.
func (p *parser) ensure(n int) error {
	for len(p.buf) <= n {
		if len(p.buf) > 0 && p.buf[len(p.buf)-1].Kind == token.TokenKindEof {
			return nil
		}
		tok, err := p.stream.Next()
		if err != nil {
			return err
		}
		p.buf = append(p.buf, tok)
	}
	return nil
}

// peekN looks n tokens ahead (0 == current), lexing as needed. Past the end of the
// stream it reports end-of-input.
func (p *parser) peekN(n int) (token.Token, error) {
	if err := p.ensure(n); err != nil {
		return token.Token{}, err
	}
	if n < len(p.buf) {
		return p.buf[n], nil
	}
	if len(p.buf) > 0 {
		last := p.buf[len(p.buf)-1]
		if last.Kind == token.TokenKindEof {
			return last, nil
		}
		return token.MakeToken(token.TokenKindEof, source.MakeSpan(last.Span.End, last.Span.End, last.Span.Pos)), nil
	}
	return token.Token{Kind: token.TokenKindEof}, nil
}

func (p *parser) peek() (token.Token, error) {
	return p.peekN(0)
}

func (p *parser) advance() (token.Token, error) {
	tok, err := p.peek()
	if err != nil {
		return token.Token{}, err
	}
	if tok.Kind != token.TokenKindEof {
		p.buf = p.buf[1:]
	}
	p.prevEnd = tok.Span.End
	return tok, nil
}

// curPos is the current token's position, for diagnostics. It reads only the
// already-buffered token (never lexes), so it cannot fail; call sites reach it
// after a successful peek, with the current token in hand.
func (p *parser) curPos() source.Pos {
	if len(p.buf) > 0 {
		return p.buf[0].Span.Pos
	}
	return source.Pos{}
}

func (p *parser) mark() (mark, error) {
	t, err := p.peek()
	if err != nil {
		return mark{}, err
	}
	return mark{start: t.Span.Start, pos: t.Span.Pos, file: t.Span.File}, nil
}

func (p *parser) finish(m mark) source.Span {
	s := source.MakeSpan(m.start, p.prevEnd, m.pos)
	s.File = m.file
	return s
}

func (p *parser) ex(kind ast.ExprKind, m mark) *ast.Expr {
	return ast.NewExpr(kind, p.finish(m))
}

func (p *parser) st(kind ast.StmtKind, m mark) *ast.Stmt {
	return ast.NewStmt(kind, p.finish(m))
}

func (p *parser) at(k token.TokenKind) (bool, error) {
	t, err := p.peek()
	if err != nil {
		return false, err
	}
	return t.Kind == k, nil
}

// atAny reports whether the current token is any of kinds.
func (p *parser) atAny(kinds ...token.TokenKind) (bool, error) {
	t, err := p.peek()
	if err != nil {
		return false, err
	}
	for _, k := range kinds {
		if t.Kind == k {
			return true, nil
		}
	}
	return false, nil
}

func (p *parser) atKw(kw token.Keyword) (bool, error) {
	t, err := p.peek()
	if err != nil {
		return false, err
	}
	return t.Kind == token.TokenKindKeyword && t.Keyword == kw, nil
}

func (p *parser) eat(k token.TokenKind) (bool, error) {
	ok, err := p.at(k)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}
	if _, err := p.advance(); err != nil {
		return false, err
	}
	return true, nil
}

func (p *parser) eatKw(kw token.Keyword) (bool, error) {
	ok, err := p.atKw(kw)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}
	if _, err := p.advance(); err != nil {
		return false, err
	}
	return true, nil
}

func (p *parser) expect(k token.TokenKind, what string) (token.Token, error) {
	t, err := p.peek()
	if err != nil {
		return token.Token{}, err
	}
	if t.Kind != k {
		return token.Token{}, parseErr(t.Span.Pos, "expected %s, found %s", what, t.Kind)
	}
	return p.advance()
}

func (p *parser) expectIdent() (string, error) {
	t, err := p.peek()
	if err != nil {
		return "", err
	}
	if t.Kind != token.TokenKindIdent {
		return "", parseErr(t.Span.Pos, "expected identifier, found %s", t.Kind)
	}
	if _, err := p.advance(); err != nil {
		return "", err
	}
	return t.Str, nil
}

// ---- program ----

// parse consumes the whole token stream and returns the AST Program. The
// returned Program's Files defaults to a single anonymous root source; a caller
// that parsed through a *Preprocessor should overwrite Files with the
// preprocessor's SourceFiles.
func (p *parser) parse() (*ast.Program, error) {
	var items ast.Stmts
	for {
		t, err := p.peek()
		if err != nil {
			return nil, err
		}
		if t.Kind == token.TokenKindEof {
			break
		}
		s, err := p.parseTopLevel()
		if err != nil {
			return nil, err
		}
		items = append(items, s)
		items = append(items, p.drainQueued()...)
	}
	// A bare parse (no preprocessor) sees a single, anonymous root source file.
	prog := &ast.Program{Items: items, Files: []source.Fileinfo{{}}}
	return prog, nil
}

// parseTopLevel parses one program-level item. Unlike parseStmt it permits the two
// constructs that are legal only at file scope: function definitions and `public`
// declarations. A plain type start may introduce either a function or a global
// variable, so it routes through parseTopLevelDecl; class definitions and every
// other construct are ordinary statements and defer to parseStmt.
func (p *parser) parseTopLevel() (*ast.Stmt, error) {
	if err := p.enterRecursion(); err != nil {
		return nil, err
	}
	defer func() { p.depth-- }()

	m, err := p.mark()
	if err != nil {
		return nil, err
	}
	t, err := p.peek()
	if err != nil {
		return nil, err
	}

	// A leading linkage modifier — `public`, `extern`, or `import` — introduces a
	// declaration. `extern`/`import` are accepted as forward-declaration markers in
	// the whole-program model (see parseModifiedDecl).
	if t.Kind == token.TokenKindKeyword {
		switch t.Keyword {
		case token.KeywordPublic, token.KeywordExtern, token.KeywordImport:
			if _, err := p.advance(); err != nil {
				return nil, err
			}
			return p.parseModifiedDecl(m, t.Keyword.String())
		}
	}
	// `class`/`union` are type starts but introduce a definition, not a function;
	// leave them to the statement parser.
	isClass := t.Kind == token.TokenKindKeyword && (t.Keyword == token.KeywordClass || t.Keyword == token.KeywordUnion)
	if !isClass {
		startsType, err := p.isTypeStart()
		if err != nil {
			return nil, err
		}
		if startsType {
			return p.parseTopLevelDecl(m, false)
		}
		implicitFn, err := p.looksLikeImplicitRetFnDef()
		if err != nil {
			return nil, err
		}
		if implicitFn {
			return p.parseImplicitRetFnDef(m, false)
		}
	}
	return p.parseStmtInner()
}

// looksLikeImplicitRetFnDef reports whether the upcoming tokens are a function
// definition whose return type is omitted (HolyC defaults it to I64), i.e.
// `Name ( params ) {`. It scans to the `(`'s matching `)` and checks for a `{`, so
// it never mistakes a paren-less call statement (`Name();`) for a definition.
func (p *parser) looksLikeImplicitRetFnDef() (bool, error) {
	t0, err := p.peekN(0)
	if err != nil {
		return false, err
	}
	if t0.Kind != token.TokenKindIdent {
		return false, nil
	}
	t1, err := p.peekN(1)
	if err != nil {
		return false, err
	}
	if t1.Kind != token.TokenKindLParen {
		return false, nil
	}
	depth := 0
	for i := 1; i < maxDeclLookahead; i++ {
		t, err := p.peekN(i)
		if err != nil {
			return false, err
		}
		switch t.Kind {
		case token.TokenKindLParen:
			depth++
		case token.TokenKindRParen:
			depth--
			if depth == 0 {
				nt, err := p.peekN(i + 1)
				if err != nil {
					return false, err
				}
				return nt.Kind == token.TokenKindLBrace, nil
			}
		case token.TokenKindEof:
			return false, nil
		}
	}
	return false, nil
}

// looksLikeImplicitParam reports whether the current token begins an untyped
// parameter (HolyC default-type rule): a bare identifier — one that is not a known
// type or in-scope type parameter — immediately followed by `,`, `)`, or `=`.
func (p *parser) looksLikeImplicitParam() (bool, error) {
	cur, err := p.peekN(0)
	if err != nil {
		return false, err
	}
	if cur.Kind != token.TokenKindIdent || p.kindIsTypeStart(cur) {
		return false, nil
	}
	nxt, err := p.peekN(1)
	if err != nil {
		return false, err
	}
	switch nxt.Kind {
	case token.TokenKindComma, token.TokenKindRParen, token.TokenKindEq:
		return true, nil
	}
	return false, nil
}

// parseImplicitRetFnDef parses a function definition whose return type was omitted,
// defaulting it to I64 (HolyC's default-type rule). The current token is the name.
func (p *parser) parseImplicitRetFnDef(m mark, isPublic bool) (*ast.Stmt, error) {
	name, err := p.expectIdent()
	if err != nil {
		return nil, err
	}
	params, varargs, err := p.parseParams()
	if err != nil {
		return nil, err
	}
	body, err := p.parseBlock()
	if err != nil {
		return nil, err
	}
	return p.st(&ast.FuncDef{
		Ret: ast.PrimTypeI64, Name: name, Params: params, Varargs: varargs, Body: body, IsPublic: isPublic,
	}, m), nil
}

// ---- type detection ----

func (p *parser) kindIsTypeStart(t token.Token) bool {
	switch t.Kind {
	case token.TokenKindKeyword:
		return t.Keyword.IsType() || t.Keyword == token.KeywordClass || t.Keyword == token.KeywordUnion
	case token.TokenKindIdent:
		_, ok := p.known[t.Str]
		return ok
	}
	return false
}

func (p *parser) isTypeStart() (bool, error) {
	t, err := p.peek()
	if err != nil {
		return false, err
	}
	return p.kindIsTypeStart(t), nil
}

// ---- types ----

func (p *parser) parseBaseType() (ast.Type, error) {
	if err := p.enterRecursion(); err != nil {
		return nil, err
	}
	defer func() { p.depth-- }()

	t0, err := p.peek()
	if err != nil {
		return nil, err
	}
	if t0.Kind == token.TokenKindKeyword && (t0.Keyword == token.KeywordClass || t0.Keyword == token.KeywordUnion) {
		t1, err := p.peekN(1)
		if err != nil {
			return nil, err
		}
		if t1.Kind == token.TokenKindLBrace {
			return nil, parseErr(p.curPos(), "anonymous class/union types are not yet supported")
		}
	}
	t, err := p.advance()
	if err != nil {
		return nil, err
	}
	switch t.Kind {
	case token.TokenKindKeyword:
		var pt ast.PrimType
		if pt.ScanString(t.Keyword.String()) == nil {
			return pt, nil
		}
		return nil, parseErr(t.Span.Pos, "`%s` is not a type", t.Keyword)
	case token.TokenKindIdent:
		return &ast.NamedType{Name: t.Str}, nil
	default:
		return nil, parseErr(t.Span.Pos, "expected a type, found %s", t.Kind)
	}
}

// parseDeclarator parses `*`… name `[dim]`…, returning the declared name and its
// fully built type. A `(` after the stars introduces a function-pointer declarator.
func (p *parser) parseDeclarator(base ast.Type) (string, ast.Type, error) {
	ty := base
	for {
		star, err := p.eat(token.TokenKindStar)
		if err != nil {
			return "", nil, err
		}
		if !star {
			break
		}
		ty = &ast.PtrType{Elem: ty}
	}
	lp, err := p.at(token.TokenKindLParen)
	if err != nil {
		return "", nil, err
	}
	if lp {
		return p.parseFuncPtrDeclarator(ty)
	}
	name, err := p.expectIdent()
	if err != nil {
		return "", nil, err
	}
	ty, err = p.parseArraySuffix(ty)
	if err != nil {
		return "", nil, err
	}
	return name, ty, nil
}

func (p *parser) parseFuncPtrDeclarator(ret ast.Type) (string, ast.Type, error) {
	if _, err := p.expect(token.TokenKindLParen, "`(`"); err != nil {
		return "", nil, err
	}
	if _, err := p.expect(token.TokenKindStar, "`*` in a function-pointer declarator"); err != nil {
		return "", nil, err
	}
	name, err := p.expectIdent()
	if err != nil {
		return "", nil, err
	}
	var dims []*ast.Expr
	for {
		lb, err := p.eat(token.TokenKindLBracket)
		if err != nil {
			return "", nil, err
		}
		if !lb {
			break
		}
		var dim *ast.Expr
		rb, err := p.at(token.TokenKindRBracket)
		if err != nil {
			return "", nil, err
		}
		if !rb {
			dim, err = p.parseExpr()
			if err != nil {
				return "", nil, err
			}
		}
		if _, err := p.expect(token.TokenKindRBracket, "`]`"); err != nil {
			return "", nil, err
		}
		dims = append(dims, dim)
	}
	if _, err := p.expect(token.TokenKindRParen, "`)`"); err != nil {
		return "", nil, err
	}
	params, err := p.parseParamTypes()
	if err != nil {
		return "", nil, err
	}
	ty := ast.Type(&ast.FuncPtrType{Ret: ret, Params: params})
	for i := len(dims) - 1; i >= 0; i-- {
		ty = &ast.ArrayType{Elem: ty, Size: dims[i]}
	}
	return name, ty, nil
}

func (p *parser) parseParamTypes() ([]ast.Type, error) {
	if _, err := p.expect(token.TokenKindLParen, "`(`"); err != nil {
		return nil, err
	}
	var params []ast.Type
	rp, err := p.at(token.TokenKindRParen)
	if err != nil {
		return nil, err
	}
	if !rp {
		for {
			ty, err := p.parseBaseType()
			if err != nil {
				return nil, err
			}
			for {
				star, err := p.eat(token.TokenKindStar)
				if err != nil {
					return nil, err
				}
				if !star {
					break
				}
				ty = &ast.PtrType{Elem: ty}
			}
			id, err := p.at(token.TokenKindIdent)
			if err != nil {
				return nil, err
			}
			if id {
				if _, err := p.advance(); err != nil { // optional parameter name, ignored
					return nil, err
				}
			}
			params = append(params, ty)
			comma, err := p.eat(token.TokenKindComma)
			if err != nil {
				return nil, err
			}
			if !comma {
				break
			}
		}
	}
	if _, err := p.expect(token.TokenKindRParen, "`)`"); err != nil {
		return nil, err
	}
	return params, nil
}

func (p *parser) parseArraySuffix(ty ast.Type) (ast.Type, error) {
	var dims []*ast.Expr
	for {
		lb, err := p.eat(token.TokenKindLBracket)
		if err != nil {
			return nil, err
		}
		if !lb {
			break
		}
		var dim *ast.Expr
		rb, err := p.at(token.TokenKindRBracket)
		if err != nil {
			return nil, err
		}
		if !rb {
			dim, err = p.parseExpr()
			if err != nil {
				return nil, err
			}
		}
		if _, err := p.expect(token.TokenKindRBracket, "`]`"); err != nil {
			return nil, err
		}
		dims = append(dims, dim)
	}
	out := ty
	for i := len(dims) - 1; i >= 0; i-- {
		out = &ast.ArrayType{Elem: out, Size: dims[i]}
	}
	return out, nil
}

// ---- statements ----

func (p *parser) parseStmt() (*ast.Stmt, error) {
	if err := p.enterRecursion(); err != nil {
		return nil, err
	}
	defer func() { p.depth-- }()
	return p.parseStmtInner()
}

func (p *parser) parseStmtInner() (*ast.Stmt, error) {
	m, err := p.mark()
	if err != nil {
		return nil, err
	}
	t, err := p.peek()
	if err != nil {
		return nil, err
	}

	// Label: `name:`, but not `name::` (a scope operator).
	if t.Kind == token.TokenKindIdent {
		t1, err := p.peekN(1)
		if err != nil {
			return nil, err
		}
		if t1.Kind == token.TokenKindColon {
			name, err := p.expectIdent()
			if err != nil {
				return nil, err
			}
			if _, err := p.advance(); err != nil { // ':'
				return nil, err
			}
			return p.st(&ast.LabelStmt{Name: name}, m), nil
		}
	}

	switch t.Kind {
	case token.TokenKindSemicolon:
		if _, err := p.advance(); err != nil {
			return nil, err
		}
		return p.st(&ast.EmptyStmt{}, m), nil
	case token.TokenKindLBrace:
		stmts, err := p.parseBlock()
		if err != nil {
			return nil, err
		}
		return p.st(&ast.BlockStmt{Stmts: stmts}, m), nil
	case token.TokenKindHash:
		return nil, parseErr(p.curPos(), "preprocessor directives are not yet supported")
	case token.TokenKindKeyword:
		switch t.Keyword {
		case token.KeywordIf:
			return p.parseIf(m)
		case token.KeywordWhile:
			return p.parseWhile(m)
		case token.KeywordDo:
			return p.parseDoWhile(m)
		case token.KeywordFor:
			return p.parseFor(m)
		case token.KeywordSwitch:
			return p.parseSwitch(m, false)
		case token.KeywordSubSwitch:
			return p.parseSwitch(m, true)
		case token.KeywordCase:
			return p.parseCase(m)
		case token.KeywordDefault:
			if _, err := p.advance(); err != nil {
				return nil, err
			}
			if _, err := p.expect(token.TokenKindColon, "`:`"); err != nil {
				return nil, err
			}
			return p.st(&ast.DefaultStmt{}, m), nil
		case token.KeywordStart:
			if _, err := p.advance(); err != nil {
				return nil, err
			}
			if _, err := p.expect(token.TokenKindColon, "`:`"); err != nil {
				return nil, err
			}
			return p.st(&ast.SwitchStart{}, m), nil
		case token.KeywordEnd:
			if _, err := p.advance(); err != nil {
				return nil, err
			}
			if _, err := p.expect(token.TokenKindColon, "`:`"); err != nil {
				return nil, err
			}
			return p.st(&ast.SwitchEnd{}, m), nil
		case token.KeywordBreak:
			if _, err := p.advance(); err != nil {
				return nil, err
			}
			if _, err := p.expect(token.TokenKindSemicolon, "`;`"); err != nil {
				return nil, err
			}
			return p.st(&ast.BreakStmt{}, m), nil
		case token.KeywordReturn:
			return p.parseReturn(m)
		case token.KeywordGoto:
			if _, err := p.advance(); err != nil {
				return nil, err
			}
			name, err := p.expectIdent()
			if err != nil {
				return nil, err
			}
			if _, err := p.expect(token.TokenKindSemicolon, "`;`"); err != nil {
				return nil, err
			}
			return p.st(&ast.GotoStmt{Label: name}, m), nil
		case token.KeywordLock:
			if _, err := p.advance(); err != nil { // lock
				return nil, err
			}
			body, err := p.parseBlock()
			if err != nil {
				return nil, err
			}
			return p.st(&ast.LockStmt{Body: body}, m), nil
		case token.KeywordTry:
			if _, err := p.advance(); err != nil {
				return nil, err
			}
			body, err := p.parseBlock()
			if err != nil {
				return nil, err
			}
			hasCatch, err := p.eatKw(token.KeywordCatch)
			if err != nil {
				return nil, err
			}
			if !hasCatch {
				return nil, parseErr(p.curPos(), "expected `catch`")
			}
			handler, err := p.parseBlock()
			if err != nil {
				return nil, err
			}
			return p.st(&ast.TryStmt{Body: body, Handler: handler}, m), nil
		case token.KeywordThrow:
			if _, err := p.advance(); err != nil {
				return nil, err
			}
			var value *ast.Expr
			atSemi, err := p.at(token.TokenKindSemicolon)
			if err != nil {
				return nil, err
			}
			if !atSemi {
				value, err = p.parseExpr()
				if err != nil {
					return nil, err
				}
			}
			if _, err := p.expect(token.TokenKindSemicolon, "`;`"); err != nil {
				return nil, err
			}
			return p.st(&ast.ThrowStmt{Value: value}, m), nil
		case token.KeywordClass, token.KeywordUnion:
			// `class Name { … }` is a definition; `class { … } v;` is a declaration.
			t1, err := p.peekN(1)
			if err != nil {
				return nil, err
			}
			if t1.Kind == token.TokenKindLBrace {
				return p.parseLocalDecl(m)
			}
			return p.parseClass(m, false)
		case token.KeywordPublic:
			return nil, parseErr(p.curPos(), "`public` is only allowed at the top level")
		default:
			if t.Keyword.IsType() {
				return p.parseLocalDecl(m)
			}
			return p.parseExprStmt(m)
		}
	default:
		ts, err := p.isTypeStart()
		if err != nil {
			return nil, err
		}
		if ts {
			return p.parseLocalDecl(m)
		}
		return p.parseExprStmt(m)
	}
}

func (p *parser) parseExprStmt(m mark) (*ast.Stmt, error) {
	e, err := p.parseExpr()
	if err != nil {
		return nil, err
	}
	if _, err := p.expect(token.TokenKindSemicolon, "`;`"); err != nil {
		return nil, err
	}
	return p.st(&ast.ExprStmt{Expr: e}, m), nil
}

func (p *parser) parseBlock() (ast.Stmts, error) {
	if _, err := p.expect(token.TokenKindLBrace, "`{`"); err != nil {
		return nil, err
	}
	var stmts ast.Stmts
	for {
		t, err := p.peek()
		if err != nil {
			return nil, err
		}
		if t.Kind == token.TokenKindRBrace {
			break
		}
		if t.Kind == token.TokenKindEof {
			return nil, parseErr(t.Span.Pos, "unexpected end of input, expected `}`")
		}
		s, err := p.parseStmt()
		if err != nil {
			return nil, err
		}
		stmts = append(stmts, s)
		stmts = append(stmts, p.drainQueued()...)
	}
	if _, err := p.expect(token.TokenKindRBrace, "`}`"); err != nil {
		return nil, err
	}
	return stmts, nil
}

func (p *parser) parseIf(m mark) (*ast.Stmt, error) {
	if _, err := p.advance(); err != nil { // if
		return nil, err
	}
	if _, err := p.expect(token.TokenKindLParen, "`(`"); err != nil {
		return nil, err
	}
	cond, err := p.parseExpr()
	if err != nil {
		return nil, err
	}
	if _, err := p.expect(token.TokenKindRParen, "`)`"); err != nil {
		return nil, err
	}
	then, err := p.parseStmt()
	if err != nil {
		return nil, err
	}
	var els *ast.Stmt
	hasElse, err := p.eatKw(token.KeywordElse)
	if err != nil {
		return nil, err
	}
	if hasElse {
		els, err = p.parseStmt()
		if err != nil {
			return nil, err
		}
	}
	return p.st(&ast.IfStmt{Cond: cond, Then: then, Else: els}, m), nil
}

func (p *parser) parseWhile(m mark) (*ast.Stmt, error) {
	if _, err := p.advance(); err != nil { // while
		return nil, err
	}
	if _, err := p.expect(token.TokenKindLParen, "`(`"); err != nil {
		return nil, err
	}
	cond, err := p.parseExpr()
	if err != nil {
		return nil, err
	}
	if _, err := p.expect(token.TokenKindRParen, "`)`"); err != nil {
		return nil, err
	}
	body, err := p.parseStmt()
	if err != nil {
		return nil, err
	}
	return p.st(&ast.WhileStmt{Cond: cond, Body: body}, m), nil
}

func (p *parser) parseDoWhile(m mark) (*ast.Stmt, error) {
	if _, err := p.advance(); err != nil { // do
		return nil, err
	}
	body, err := p.parseStmt()
	if err != nil {
		return nil, err
	}
	hasWhile, err := p.eatKw(token.KeywordWhile)
	if err != nil {
		return nil, err
	}
	if !hasWhile {
		return nil, parseErr(p.curPos(), "expected `while`")
	}
	if _, err := p.expect(token.TokenKindLParen, "`(`"); err != nil {
		return nil, err
	}
	cond, err := p.parseExpr()
	if err != nil {
		return nil, err
	}
	if _, err := p.expect(token.TokenKindRParen, "`)`"); err != nil {
		return nil, err
	}
	if _, err := p.expect(token.TokenKindSemicolon, "`;`"); err != nil {
		return nil, err
	}
	return p.st(&ast.DoWhileStmt{Body: body, Cond: cond}, m), nil
}

func (p *parser) parseFor(m mark) (*ast.Stmt, error) {
	if _, err := p.advance(); err != nil { // for
		return nil, err
	}
	if _, err := p.expect(token.TokenKindLParen, "`(`"); err != nil {
		return nil, err
	}

	var init *ast.Stmt
	noInit, err := p.eat(token.TokenKindSemicolon)
	if err != nil {
		return nil, err
	}
	if !noInit {
		im, err := p.mark()
		if err != nil {
			return nil, err
		}
		ts, err := p.isTypeStart()
		if err != nil {
			return nil, err
		}
		if ts {
			base, err := p.parseBaseType()
			if err != nil {
				return nil, err
			}
			dm, err := p.mark()
			if err != nil {
				return nil, err
			}
			name, ty, err := p.parseDeclarator(base)
			if err != nil {
				return nil, err
			}
			decls, err := p.parseDeclList(base, name, ty, dm, false)
			if err != nil {
				return nil, err
			}
			init = p.st(&ast.VarDecl{Decls: decls}, im)
		} else {
			e, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			init = p.st(&ast.ExprStmt{Expr: e}, im)
		}
		if _, err := p.expect(token.TokenKindSemicolon, "`;`"); err != nil {
			return nil, err
		}
	}

	var cond *ast.Expr
	atSemi, err := p.at(token.TokenKindSemicolon)
	if err != nil {
		return nil, err
	}
	if !atSemi {
		cond, err = p.parseExpr()
		if err != nil {
			return nil, err
		}
	}
	if _, err := p.expect(token.TokenKindSemicolon, "`;`"); err != nil {
		return nil, err
	}

	var step *ast.Expr
	atRParen, err := p.at(token.TokenKindRParen)
	if err != nil {
		return nil, err
	}
	if !atRParen {
		step, err = p.parseExpr()
		if err != nil {
			return nil, err
		}
	}
	if _, err := p.expect(token.TokenKindRParen, "`)`"); err != nil {
		return nil, err
	}

	body, err := p.parseStmt()
	if err != nil {
		return nil, err
	}
	return p.st(&ast.ForStmt{Init: init, Cond: cond, Step: step, Body: body}, m), nil
}

func (p *parser) parseSwitch(m mark, sub bool) (*ast.Stmt, error) {
	if _, err := p.advance(); err != nil { // switch / sub_switch
		return nil, err
	}
	// HolyC `switch [expr]` is the no-bounds-check form; `switch (expr)` is checked.
	// `sub_switch` accepts the same two delimiters. The `[` is already consumed by
	// eat; otherwise expect a `(`.
	noBounds, err := p.eat(token.TokenKindLBracket)
	if err != nil {
		return nil, err
	}
	closeKind, closeSpell := token.TokenKindRBracket, "`]`"
	if !noBounds {
		if _, err := p.expect(token.TokenKindLParen, "`(`"); err != nil {
			return nil, err
		}
		closeKind, closeSpell = token.TokenKindRParen, "`)`"
	}
	cond, err := p.parseExpr()
	if err != nil {
		return nil, err
	}
	if _, err := p.expect(closeKind, closeSpell); err != nil {
		return nil, err
	}
	body, err := p.parseStmt()
	if err != nil {
		return nil, err
	}
	return p.st(&ast.SwitchStmt{Cond: cond, Body: body, NoBounds: noBounds, Sub: sub}, m), nil
}

func (p *parser) parseCase(m mark) (*ast.Stmt, error) {
	if _, err := p.advance(); err != nil { // case
		return nil, err
	}
	var lo, hi *ast.Expr
	atColon, err := p.at(token.TokenKindColon)
	if err != nil {
		return nil, err
	}
	if !atColon {
		lo, err = p.parseAssign()
		if err != nil {
			return nil, err
		}
		isRange, err := p.eat(token.TokenKindDotDotDot) // HolyC range label: `case lo ... hi:`
		if err != nil {
			return nil, err
		}
		if isRange {
			hi, err = p.parseAssign()
			if err != nil {
				return nil, err
			}
		}
	}
	if _, err := p.expect(token.TokenKindColon, "`:`"); err != nil {
		return nil, err
	}
	return p.st(&ast.CaseStmt{Lo: lo, Hi: hi}, m), nil
}

func (p *parser) parseReturn(m mark) (*ast.Stmt, error) {
	if _, err := p.advance(); err != nil { // return
		return nil, err
	}
	var val *ast.Expr
	atSemi, err := p.at(token.TokenKindSemicolon)
	if err != nil {
		return nil, err
	}
	if !atSemi {
		val, err = p.parseAssign()
		if err != nil {
			return nil, err
		}
	}
	if _, err := p.expect(token.TokenKindSemicolon, "`;`"); err != nil {
		return nil, err
	}
	return p.st(&ast.ReturnStmt{Value: val}, m), nil
}

// ---- declarations ----

// parseModifiedDecl parses a declaration introduced by a leading linkage modifier
// (`public`, `extern`, or `import`), already consumed; modifier is its spelling for
// diagnostics. In the whole-program model these all mean "visible": `extern` and
// `import` are accepted as forward-declaration/external-symbol markers (their
// TempleOS load-time/asm-binding nuances have no analog here), so the declared
// symbol is treated as public.
func (p *parser) parseModifiedDecl(m mark, modifier string) (*ast.Stmt, error) {
	t, err := p.peek()
	if err != nil {
		return nil, err
	}
	if t.Kind == token.TokenKindKeyword && (t.Keyword == token.KeywordClass || t.Keyword == token.KeywordUnion) {
		t1, err := p.peekN(1)
		if err != nil {
			return nil, err
		}
		if t1.Kind == token.TokenKindLBrace {
			return p.parseTopLevelDecl(m, true)
		}
		return p.parseClass(m, true)
	}
	ts, err := p.isTypeStart()
	if err != nil {
		return nil, err
	}
	if ts {
		return p.parseTopLevelDecl(m, true)
	}
	implicitFn, err := p.looksLikeImplicitRetFnDef()
	if err != nil {
		return nil, err
	}
	if implicitFn {
		return p.parseImplicitRetFnDef(m, true)
	}
	return nil, parseErr(p.curPos(), "expected a declaration after `%s`", modifier)
}

// declHead is the type and declarator shared by every declaration: the base type,
// the declared name and its built type, and a mark at the start of the declarator.
type declHead struct {
	base ast.Type
	name string
	ty   ast.Type
	mark mark
}

func (p *parser) parseDeclHead() (declHead, error) {
	base, err := p.parseBaseType()
	if err != nil {
		return declHead{}, err
	}
	dm, err := p.mark()
	if err != nil {
		return declHead{}, err
	}
	name, ty, err := p.parseDeclarator(base)
	if err != nil {
		return declHead{}, err
	}
	return declHead{base: base, name: name, ty: ty, mark: dm}, nil
}

// parseTopLevelDecl parses a top-level declaration: a function definition or
// prototype when a `(` follows the declarator, otherwise a variable declaration.
func (p *parser) parseTopLevelDecl(m mark, isPublic bool) (*ast.Stmt, error) {
	h, err := p.parseDeclHead()
	if err != nil {
		return nil, err
	}
	isFunc, err := p.at(token.TokenKindLParen)
	if err != nil {
		return nil, err
	}
	if isFunc {
		params, varargs, err := p.parseParams()
		if err != nil {
			return nil, err
		}
		var body ast.Stmts // nil => prototype
		hasBody, err := p.at(token.TokenKindLBrace)
		if err != nil {
			return nil, err
		}
		if hasBody {
			body, err = p.parseBlock()
			if err != nil {
				return nil, err
			}
		} else if _, err := p.expect(token.TokenKindSemicolon, "`;` or a function body"); err != nil {
			return nil, err
		}
		return p.st(&ast.FuncDef{
			Ret: h.ty, Name: h.name, Params: params, Varargs: varargs, Body: body, IsPublic: isPublic,
		}, m), nil
	}
	return p.parseDeclStmt(m, h, isPublic)
}

// parseLocalDecl parses a variable declaration inside a block. Unlike a top-level
// declaration it may not introduce a function: a `(` after the declarator is
// rejected, since functions may only be defined at the top level.
func (p *parser) parseLocalDecl(m mark) (*ast.Stmt, error) {
	h, err := p.parseDeclHead()
	if err != nil {
		return nil, err
	}
	isFunc, err := p.at(token.TokenKindLParen)
	if err != nil {
		return nil, err
	}
	if isFunc {
		return nil, parseErr(p.curPos(), "functions may only be defined at the top level")
	}
	return p.parseDeclStmt(m, h, false)
}

func (p *parser) parseDeclStmt(m mark, h declHead, isPublic bool) (*ast.Stmt, error) {
	decls, err := p.parseDeclList(h.base, h.name, h.ty, h.mark, isPublic)
	if err != nil {
		return nil, err
	}
	if _, err := p.expect(token.TokenKindSemicolon, "`;`"); err != nil {
		return nil, err
	}
	return p.st(&ast.VarDecl{Decls: decls}, m), nil
}

func (p *parser) parseDeclList(base ast.Type, firstName string, firstTy ast.Type, firstMark mark, isPublic bool) ([]ast.Declarator, error) {
	first, err := p.finishDeclarator(firstName, firstTy, firstMark, isPublic)
	if err != nil {
		return nil, err
	}
	decls := []ast.Declarator{first}
	for {
		comma, err := p.eat(token.TokenKindComma)
		if err != nil {
			return nil, err
		}
		if !comma {
			break
		}
		dm, err := p.mark()
		if err != nil {
			return nil, err
		}
		name, ty, err := p.parseDeclarator(base)
		if err != nil {
			return nil, err
		}
		d, err := p.finishDeclarator(name, ty, dm, isPublic)
		if err != nil {
			return nil, err
		}
		decls = append(decls, d)
	}
	return decls, nil
}

func (p *parser) finishDeclarator(name string, ty ast.Type, m mark, isPublic bool) (ast.Declarator, error) {
	var init *ast.Expr
	hasInit, err := p.eat(token.TokenKindEq)
	if err != nil {
		return ast.Declarator{}, err
	}
	if hasInit {
		init, err = p.parseInitializer()
		if err != nil {
			return ast.Declarator{}, err
		}
	}
	return ast.Declarator{Name: name, Ty: ty, Init: init, Span: p.finish(m), IsPublic: isPublic}, nil
}

func (p *parser) parseInitializer() (*ast.Expr, error) {
	brace, err := p.at(token.TokenKindLBrace)
	if err != nil {
		return nil, err
	}
	if brace {
		return p.parseInitList()
	}
	return p.parseAssign()
}

func (p *parser) parseInitList() (*ast.Expr, error) {
	m, err := p.mark()
	if err != nil {
		return nil, err
	}
	if _, err := p.expect(token.TokenKindLBrace, "`{`"); err != nil {
		return nil, err
	}
	dot, err := p.at(token.TokenKindDot)
	if err != nil {
		return nil, err
	}
	if dot {
		return p.parseDesignatedInit(m)
	}
	var items ast.Exprs
	for {
		rb, err := p.at(token.TokenKindRBrace)
		if err != nil {
			return nil, err
		}
		if rb {
			break
		}
		it, err := p.parseInitializer()
		if err != nil {
			return nil, err
		}
		items = append(items, it)
		comma, err := p.eat(token.TokenKindComma)
		if err != nil {
			return nil, err
		}
		if !comma {
			break
		}
	}
	if _, err := p.expect(token.TokenKindRBrace, "`}`"); err != nil {
		return nil, err
	}
	return p.ex(&ast.InitList{Elems: items}, m), nil
}

func (p *parser) parseDesignatedInit(m mark) (*ast.Expr, error) {
	var items []ast.FieldInit
	for {
		rb, err := p.at(token.TokenKindRBrace)
		if err != nil {
			return nil, err
		}
		if rb {
			break
		}
		if _, err := p.expect(token.TokenKindDot, "`.`"); err != nil {
			return nil, err
		}
		name, err := p.expectIdent()
		if err != nil {
			return nil, err
		}
		if _, err := p.expect(token.TokenKindEq, "`=`"); err != nil {
			return nil, err
		}
		val, err := p.parseInitializer()
		if err != nil {
			return nil, err
		}
		items = append(items, ast.FieldInit{Name: name, Value: val})
		comma, err := p.eat(token.TokenKindComma)
		if err != nil {
			return nil, err
		}
		if !comma {
			break
		}
	}
	if _, err := p.expect(token.TokenKindRBrace, "`}`"); err != nil {
		return nil, err
	}
	return p.ex(&ast.DesignatedInit{Fields: items}, m), nil
}

func (p *parser) parseParams() ([]ast.Param, bool, error) {
	if _, err := p.expect(token.TokenKindLParen, "`(`"); err != nil {
		return nil, false, err
	}
	var params []ast.Param
	varargs := false
	rp, err := p.at(token.TokenKindRParen)
	if err != nil {
		return nil, false, err
	}
	if !rp {
		for {
			isVarargs, err := p.eat(token.TokenKindDotDotDot)
			if err != nil {
				return nil, false, err
			}
			if isVarargs {
				varargs = true
				break
			}
			pm, err := p.mark()
			if err != nil {
				return nil, false, err
			}
			// HolyC default-type rule: an untyped parameter — a bare name followed
			// by `,`, `)`, or `=` — has type I64. Only an identifier that is not a
			// known type takes this path, so `F(KnownType)` still means an unnamed
			// parameter of that type.
			implicit, err := p.looksLikeImplicitParam()
			if err != nil {
				return nil, false, err
			}
			var ty ast.Type
			var name string
			if implicit {
				name, err = p.expectIdent()
				if err != nil {
					return nil, false, err
				}
				ty = ast.PrimTypeI64
			} else {
				ty, err = p.parseBaseType()
				if err != nil {
					return nil, false, err
				}
				for {
					star, err := p.eat(token.TokenKindStar)
					if err != nil {
						return nil, false, err
					}
					if !star {
						break
					}
					ty = &ast.PtrType{Elem: ty}
				}
				isFuncPtr, err := p.at(token.TokenKindLParen)
				if err != nil {
					return nil, false, err
				}
				if isFuncPtr {
					name, ty, err = p.parseFuncPtrDeclarator(ty)
					if err != nil {
						return nil, false, err
					}
				} else {
					id, err := p.at(token.TokenKindIdent)
					if err != nil {
						return nil, false, err
					}
					if id {
						name, err = p.expectIdent()
						if err != nil {
							return nil, false, err
						}
					}
					ty, err = p.parseArraySuffix(ty)
					if err != nil {
						return nil, false, err
					}
				}
			}
			var def *ast.Expr
			hasDefault, err := p.eat(token.TokenKindEq)
			if err != nil {
				return nil, false, err
			}
			if hasDefault {
				def, err = p.parseAssign()
				if err != nil {
					return nil, false, err
				}
			}
			params = append(params, ast.Param{Ty: ty, Name: name, Default: def, Span: p.finish(pm)})
			comma, err := p.eat(token.TokenKindComma)
			if err != nil {
				return nil, false, err
			}
			if !comma {
				break
			}
		}
	}
	if _, err := p.expect(token.TokenKindRParen, "`)`"); err != nil {
		return nil, false, err
	}
	return params, varargs, nil
}

func (p *parser) parseClass(m mark, isPublic bool) (*ast.Stmt, error) {
	kw, err := p.advance() // class | union
	if err != nil {
		return nil, err
	}
	isUnion := kw.Keyword == token.KeywordUnion
	name, err := p.expectIdent()
	if err != nil {
		return nil, err
	}
	// Register the name up front so self-referential fields (`Foo *next;`) parse.
	p.known[name] = struct{}{}
	isForward, err := p.at(token.TokenKindSemicolon)
	if err != nil {
		return nil, err
	}
	if isForward { // forward declaration
		if _, err := p.advance(); err != nil {
			return nil, err
		}
		return p.st(&ast.EmptyStmt{}, m), nil
	}
	var base string
	hasBase, err := p.eat(token.TokenKindColon)
	if err != nil {
		return nil, err
	}
	if hasBase {
		base, err = p.expectIdent()
		if err != nil {
			return nil, err
		}
	}
	fields, err := p.parseClassFields()
	if err != nil {
		return nil, err
	}
	// HolyC inline instance declaration: `class Foo {…} a, b;` declares the type and
	// one or more variables of it. The variables become a VarDecl queued right after
	// this ClassDef.
	isInst, err := p.looksLikeInlineInstance()
	if err != nil {
		return nil, err
	}
	var instStmt *ast.Stmt
	if isInst {
		instStmt, err = p.parseInlineInstances(name, isPublic)
		if err != nil {
			return nil, err
		}
	}
	if _, err := p.eat(token.TokenKindSemicolon); err != nil { // optional trailing `;`
		return nil, err
	}
	if instStmt != nil {
		p.queued = append(p.queued, instStmt)
	}
	return p.st(&ast.ClassDef{IsUnion: isUnion, Name: name, Base: base, Fields: fields, IsPublic: isPublic}, m), nil
}

// looksLikeInlineInstance reports whether one or more variable declarators follow a
// class body (`class Foo {…} a, b;`), distinguishing them from a following
// statement: it accepts `(*)* Ident` followed by `,`, `;`, `=`, or `[`. So
// `class P {…} OtherType y;` is correctly left as a separate declaration.
func (p *parser) looksLikeInlineInstance() (bool, error) {
	i := 0
	for {
		t, err := p.peekN(i)
		if err != nil {
			return false, err
		}
		if t.Kind != token.TokenKindStar {
			break
		}
		i++
	}
	nm, err := p.peekN(i)
	if err != nil {
		return false, err
	}
	if nm.Kind != token.TokenKindIdent {
		return false, nil
	}
	nt, err := p.peekN(i + 1)
	if err != nil {
		return false, err
	}
	switch nt.Kind {
	case token.TokenKindComma, token.TokenKindSemicolon, token.TokenKindEq, token.TokenKindLBracket:
		return true, nil
	}
	return false, nil
}

// parseInlineInstances parses the variable declarator list of an inline instance
// declaration into a VarDecl of the just-defined class type. The terminating `;` is
// consumed by the caller.
func (p *parser) parseInlineInstances(className string, isPublic bool) (*ast.Stmt, error) {
	base := ast.Type(&ast.NamedType{Name: className})
	dm, err := p.mark()
	if err != nil {
		return nil, err
	}
	name, ty, err := p.parseDeclarator(base)
	if err != nil {
		return nil, err
	}
	decls, err := p.parseDeclList(base, name, ty, dm, isPublic)
	if err != nil {
		return nil, err
	}
	return p.st(&ast.VarDecl{Decls: decls}, dm), nil
}

func (p *parser) parseClassFields() ([]ast.Declarator, error) {
	if _, err := p.expect(token.TokenKindLBrace, "`{`"); err != nil {
		return nil, err
	}
	var fields []ast.Declarator
	for {
		t, err := p.peek()
		if err != nil {
			return nil, err
		}
		if t.Kind == token.TokenKindRBrace {
			break
		}
		if t.Kind == token.TokenKindEof {
			return nil, parseErr(t.Span.Pos, "unexpected end of input in class body, expected `}`")
		}
		// An anonymous embedded union/struct (`union { … };` or `class { … };`)
		// promotes its members into the enclosing class. Lower it to a synthetic
		// named aggregate plus a `$anon`-prefixed field that sema and the layout pass
		// recognise and promote.
		if t.Kind == token.TokenKindKeyword && (t.Keyword == token.KeywordUnion || t.Keyword == token.KeywordClass) {
			t1, err := p.peekN(1)
			if err != nil {
				return nil, err
			}
			if t1.Kind == token.TokenKindLBrace {
				grpMark, err := p.mark()
				if err != nil {
					return nil, err
				}
				isU := t.Keyword == token.KeywordUnion
				if _, err := p.advance(); err != nil { // class | union
					return nil, err
				}
				inner, err := p.parseClassFields()
				if err != nil {
					return nil, err
				}
				if _, err := p.expect(token.TokenKindSemicolon, "`;`"); err != nil {
					return nil, err
				}
				anon := fmt.Sprintf("$anon%d", p.anonCount)
				p.anonCount++
				p.known[anon] = struct{}{}
				p.queued = append(p.queued,
					p.st(&ast.ClassDef{IsUnion: isU, Name: anon, Fields: inner, IsPublic: true}, grpMark))
				fields = append(fields, ast.Declarator{Name: anon, Ty: &ast.NamedType{Name: anon}, Span: p.finish(grpMark)})
				continue
			}
		}
		fieldBase, err := p.parseBaseType()
		if err != nil {
			return nil, err
		}
		dm, err := p.mark()
		if err != nil {
			return nil, err
		}
		name, ty, err := p.parseDeclarator(fieldBase)
		if err != nil {
			return nil, err
		}
		meta, err := p.parseFieldMeta()
		if err != nil {
			return nil, err
		}
		fields = append(fields, ast.Declarator{Name: name, Ty: ty, Span: p.finish(dm), Meta: meta})
		for {
			comma, err := p.eat(token.TokenKindComma)
			if err != nil {
				return nil, err
			}
			if !comma {
				break
			}
			dm, err := p.mark()
			if err != nil {
				return nil, err
			}
			n, t2, err := p.parseDeclarator(fieldBase)
			if err != nil {
				return nil, err
			}
			meta, err := p.parseFieldMeta()
			if err != nil {
				return nil, err
			}
			fields = append(fields, ast.Declarator{Name: n, Ty: t2, Span: p.finish(dm), Meta: meta})
		}
		if _, err := p.expect(token.TokenKindSemicolon, "`;`"); err != nil {
			return nil, err
		}
	}
	if _, err := p.expect(token.TokenKindRBrace, "`}`"); err != nil {
		return nil, err
	}
	return fields, nil
}

// parseFieldMeta parses HolyC member metadata that may follow a class-field
// declarator: zero or more `key value` pairs, where key is an identifier (e.g.
// `format`, `data`) and value is a string or integer literal. It stops at the `,`
// or `;` that ends the declarator.
func (p *parser) parseFieldMeta() ([]ast.FieldMeta, error) {
	var meta []ast.FieldMeta
	for {
		isKey, err := p.at(token.TokenKindIdent)
		if err != nil {
			return nil, err
		}
		if !isKey {
			return meta, nil
		}
		key, err := p.expectIdent()
		if err != nil {
			return nil, err
		}
		v, err := p.peek()
		if err != nil {
			return nil, err
		}
		switch v.Kind {
		case token.TokenKindStr:
			meta = append(meta, ast.FieldMeta{Key: key, Str: v.Str, IsStr: true})
		case token.TokenKindInt:
			meta = append(meta, ast.FieldMeta{Key: key, Int: v.Int})
		default:
			return nil, parseErr(v.Span.Pos, "member metadata `%s` expects a string or integer value", key)
		}
		if _, err := p.advance(); err != nil {
			return nil, err
		}
	}
}

// ---- expressions ----

func (p *parser) parseExpr() (*ast.Expr, error) {
	m, err := p.mark()
	if err != nil {
		return nil, err
	}
	first, err := p.parseAssign()
	if err != nil {
		return nil, err
	}
	atComma, err := p.at(token.TokenKindComma)
	if err != nil {
		return nil, err
	}
	if !atComma {
		return first, nil
	}
	items := ast.Exprs{first}
	for {
		comma, err := p.eat(token.TokenKindComma)
		if err != nil {
			return nil, err
		}
		if !comma {
			break
		}
		e, err := p.parseAssign()
		if err != nil {
			return nil, err
		}
		items = append(items, e)
	}
	return p.ex(&ast.CommaExpr{Exprs: items}, m), nil
}

// parseAssign handles the assignment level (right-associative).
func (p *parser) parseAssign() (*ast.Expr, error) {
	m, err := p.mark()
	if err != nil {
		return nil, err
	}
	// HolyC has no conditional (?:) operator; the assignment level sits directly on
	// top of the binary-operator level.
	lhs, err := p.parseBinary(0)
	if err != nil {
		return nil, err
	}
	t, err := p.peek()
	if err != nil {
		return nil, err
	}
	if op, ok := assignOp(t.Kind); ok {
		if _, err := p.advance(); err != nil {
			return nil, err
		}
		val, err := p.parseAssign()
		if err != nil {
			return nil, err
		}
		return p.ex(&ast.AssignExpr{Op: op, Target: lhs, Value: val}, m), nil
	}
	return lhs, nil
}

// parseBinary climbs precedence: minBp is the minimum binding power an operator
// must have to be consumed at this level.
func (p *parser) parseBinary(minBp int) (*ast.Expr, error) {
	m, err := p.mark()
	if err != nil {
		return nil, err
	}
	lhs, err := p.parseUnary()
	if err != nil {
		return nil, err
	}
	for {
		t, err := p.peek()
		if err != nil {
			return nil, err
		}
		op, bp, ok := infixOp(t.Kind)
		if !ok || bp < minBp {
			break
		}
		if _, err := p.advance(); err != nil {
			return nil, err
		}
		// Left-assoc: the right side binds one tighter. Right-assoc (`` ` ``)
		// recurses at the same power so a`b`c parses as a`(b`c).
		rhsMin := bp + 1
		if isRightAssoc(op) {
			rhsMin = bp
		}
		rhs, err := p.parseBinary(rhsMin)
		if err != nil {
			return nil, err
		}

		// HolyC chained range comparisons: `a < b < c` means `a < b && b < c`.
		chained, err := p.nextIsChainCmp(bp)
		if err != nil {
			return nil, err
		}
		if isChainCmp(op) && chained {
			chain := p.bin(op, lhs, rhs, m)
			prev := rhs
			for {
				more, err := p.nextIsChainCmp(bp)
				if err != nil {
					return nil, err
				}
				if !more {
					break
				}
				t2, err := p.peek()
				if err != nil {
					return nil, err
				}
				op2, _, _ := infixOp(t2.Kind)
				if _, err := p.advance(); err != nil {
					return nil, err
				}
				next, err := p.parseBinary(bp + 1)
				if err != nil {
					return nil, err
				}
				chain = p.bin(ast.BinOpAnd, chain, p.bin(op2, prev, next, m), m)
				prev = next
			}
			lhs = chain
		} else {
			lhs = p.bin(op, lhs, rhs, m)
		}
	}
	return lhs, nil
}

func (p *parser) bin(op ast.BinOp, lhs, rhs *ast.Expr, m mark) *ast.Expr {
	return p.ex(&ast.BinaryExpr{Op: op, Lhs: lhs, Rhs: rhs}, m)
}

func (p *parser) nextIsChainCmp(bp int) (bool, error) {
	t, err := p.peek()
	if err != nil {
		return false, err
	}
	op, b, ok := infixOp(t.Kind)
	return ok && b == bp && isChainCmp(op), nil
}

func (p *parser) parseUnary() (*ast.Expr, error) {
	if err := p.enterRecursion(); err != nil {
		return nil, err
	}
	defer func() { p.depth-- }()

	m, err := p.mark()
	if err != nil {
		return nil, err
	}
	t, err := p.peek()
	if err != nil {
		return nil, err
	}
	if op, ok := prefixOp(t.Kind); ok {
		if _, err := p.advance(); err != nil {
			return nil, err
		}
		e, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		return p.ex(&ast.UnaryExpr{Op: op, Expr: e}, m), nil
	}
	isSizeof, err := p.atKw(token.KeywordSizeof)
	if err != nil {
		return nil, err
	}
	if isSizeof {
		return p.parseSizeof(m)
	}
	isOffset, err := p.atKw(token.KeywordOffset)
	if err != nil {
		return nil, err
	}
	if isOffset {
		return p.parseOffset(m)
	}
	// Cast: `(` Type `)` unary, distinguished from a parenthesised expression by
	// peeking whether a type name follows the `(`.
	if t.Kind == token.TokenKindLParen {
		t1, err := p.peekN(1)
		if err != nil {
			return nil, err
		}
		if p.kindIsTypeStart(t1) {
			return p.parseCast(m)
		}
	}
	return p.parsePostfix()
}

func (p *parser) parseSizeof(m mark) (*ast.Expr, error) {
	if _, err := p.advance(); err != nil { // sizeof
		return nil, err
	}
	if _, err := p.expect(token.TokenKindLParen, "`(`"); err != nil {
		return nil, err
	}
	var kind ast.ExprKind
	ts, err := p.isTypeStart()
	if err != nil {
		return nil, err
	}
	if ts {
		ty, err := p.parseBaseType()
		if err != nil {
			return nil, err
		}
		for {
			star, err := p.eat(token.TokenKindStar)
			if err != nil {
				return nil, err
			}
			if !star {
				break
			}
			ty = &ast.PtrType{Elem: ty}
		}
		kind = &ast.SizeofExpr{Type: ty}
	} else {
		e, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		kind = &ast.SizeofExpr{Expr: e}
	}
	if _, err := p.expect(token.TokenKindRParen, "`)`"); err != nil {
		return nil, err
	}
	return p.ex(kind, m), nil
}

func (p *parser) parseOffset(m mark) (*ast.Expr, error) {
	if _, err := p.advance(); err != nil { // offset
		return nil, err
	}
	if _, err := p.expect(token.TokenKindLParen, "`(`"); err != nil {
		return nil, err
	}
	base, err := p.parseBaseType()
	if err != nil {
		return nil, err
	}
	named, ok := base.(*ast.NamedType)
	if !ok {
		return nil, parseErr(m.pos, "offset() expects a class member, e.g. offset(Class.field)")
	}
	var path []string
	if _, err := p.expect(token.TokenKindDot, "`.`"); err != nil {
		return nil, err
	}
	first, err := p.expectIdent()
	if err != nil {
		return nil, err
	}
	path = append(path, first)
	for {
		dot, err := p.eat(token.TokenKindDot)
		if err != nil {
			return nil, err
		}
		if !dot {
			break
		}
		nm, err := p.expectIdent()
		if err != nil {
			return nil, err
		}
		path = append(path, nm)
	}
	if _, err := p.expect(token.TokenKindRParen, "`)`"); err != nil {
		return nil, err
	}
	return p.ex(&ast.OffsetExpr{Class: named.Name, Path: path}, m), nil
}

func (p *parser) parseCast(m mark) (*ast.Expr, error) {
	if _, err := p.expect(token.TokenKindLParen, "`(`"); err != nil {
		return nil, err
	}
	ty, err := p.parseBaseType()
	if err != nil {
		return nil, err
	}
	for {
		star, err := p.eat(token.TokenKindStar)
		if err != nil {
			return nil, err
		}
		if !star {
			break
		}
		ty = &ast.PtrType{Elem: ty}
	}
	if _, err := p.expect(token.TokenKindRParen, "`)`"); err != nil {
		return nil, err
	}
	e, err := p.parseUnary()
	if err != nil {
		return nil, err
	}
	return p.ex(&ast.CastExpr{Ty: ty, Expr: e}, m), nil
}

func (p *parser) parsePostfix() (*ast.Expr, error) {
	m, err := p.mark()
	if err != nil {
		return nil, err
	}
	e, err := p.parsePrimary()
	if err != nil {
		return nil, err
	}
	for {
		t, err := p.peek()
		if err != nil {
			return nil, err
		}
		switch t.Kind {
		case token.TokenKindLParen:
			if _, err := p.advance(); err != nil {
				return nil, err
			}
			args, err := p.parseCallArgs()
			if err != nil {
				return nil, err
			}
			if _, err := p.expect(token.TokenKindRParen, "`)`"); err != nil {
				return nil, err
			}
			e = p.ex(&ast.CallExpr{Callee: e, Args: args}, m)
		case token.TokenKindLBracket:
			if _, err := p.advance(); err != nil {
				return nil, err
			}
			index, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			if _, err := p.expect(token.TokenKindRBracket, "`]`"); err != nil {
				return nil, err
			}
			e = p.ex(&ast.IndexExpr{Base: e, Index: index}, m)
		case token.TokenKindDot:
			if _, err := p.advance(); err != nil {
				return nil, err
			}
			field, err := p.expectIdent()
			if err != nil {
				return nil, err
			}
			e = p.ex(&ast.MemberExpr{Base: e, Field: field, Arrow: false}, m)
		case token.TokenKindArrow:
			if _, err := p.advance(); err != nil {
				return nil, err
			}
			field, err := p.expectIdent()
			if err != nil {
				return nil, err
			}
			e = p.ex(&ast.MemberExpr{Base: e, Field: field, Arrow: true}, m)
		case token.TokenKindPlusPlus:
			if _, err := p.advance(); err != nil {
				return nil, err
			}
			e = p.ex(&ast.PostfixExpr{Op: ast.PostOpInc, Expr: e}, m)
		case token.TokenKindMinusMinus:
			if _, err := p.advance(); err != nil {
				return nil, err
			}
			e = p.ex(&ast.PostfixExpr{Op: ast.PostOpDec, Expr: e}, m)
		default:
			return e, nil
		}
	}
}

func (p *parser) parseCallArgs() (ast.Exprs, error) {
	var args ast.Exprs
	rp, err := p.at(token.TokenKindRParen)
	if err != nil {
		return nil, err
	}
	if rp {
		return args, nil
	}
	for {
		// An empty slot — `F(,6)`, `F(a,,c)`, `F(a,)` — is a skipped argument that
		// takes the parameter's default value (HolyC allows defaults in any
		// position). It is recorded as a nil entry in the argument list.
		empty, err := p.atAny(token.TokenKindComma, token.TokenKindRParen)
		if err != nil {
			return nil, err
		}
		if empty {
			args = append(args, nil)
		} else {
			a, err := p.parseAssign()
			if err != nil {
				return nil, err
			}
			args = append(args, a)
		}
		comma, err := p.eat(token.TokenKindComma)
		if err != nil {
			return nil, err
		}
		if !comma {
			break
		}
	}
	return args, nil
}

func (p *parser) parsePrimary() (*ast.Expr, error) {
	m, err := p.mark()
	if err != nil {
		return nil, err
	}
	t, err := p.advance()
	if err != nil {
		return nil, err
	}
	switch t.Kind {
	case token.TokenKindInt:
		return p.ex(&ast.IntLit{Value: t.Int}, m), nil
	case token.TokenKindFloat:
		return p.ex(&ast.FloatLit{Value: t.Float}, m), nil
	case token.TokenKindStr:
		return p.ex(&ast.StrLit{Value: t.Str}, m), nil
	case token.TokenKindChar:
		return p.ex(&ast.CharLit{Value: t.Int}, m), nil
	case token.TokenKindKeyword:
		// `lastclass` is a default-argument value standing for the class name of the
		// preceding argument (resolved per call site during lowering).
		if t.Keyword == token.KeywordLastclass {
			return p.ex(&ast.LastClassExpr{}, m), nil
		}
		return nil, parseErr(t.Span.Pos, "expected an expression, found %s", t.Kind)
	case token.TokenKindIdent:
		return p.ex(&ast.Ident{Name: t.Str}, m), nil
	case token.TokenKindLParen:
		inner, err := p.parseAssign()
		if err != nil {
			return nil, err
		}
		if _, err := p.expect(token.TokenKindRParen, "`)`"); err != nil {
			return nil, err
		}
		return inner, nil
	default:
		return nil, parseErr(t.Span.Pos, "expected an expression, found %s", t.Kind)
	}
}

// ---- operator tables ----

func assignOp(k token.TokenKind) (ast.AssignOp, bool) {
	switch k {
	case token.TokenKindEq:
		return ast.AssignOpAssign, true
	case token.TokenKindPlusEq:
		return ast.AssignOpAdd, true
	case token.TokenKindMinusEq:
		return ast.AssignOpSub, true
	case token.TokenKindStarEq:
		return ast.AssignOpMul, true
	case token.TokenKindSlashEq:
		return ast.AssignOpDiv, true
	case token.TokenKindPercentEq:
		return ast.AssignOpMod, true
	case token.TokenKindAmpEq:
		return ast.AssignOpBitAnd, true
	case token.TokenKindPipeEq:
		return ast.AssignOpBitOr, true
	case token.TokenKindCaretEq:
		return ast.AssignOpBitXor, true
	case token.TokenKindShlEq:
		return ast.AssignOpShl, true
	case token.TokenKindShrEq:
		return ast.AssignOpShr, true
	}
	return 0, false
}

func isChainCmp(op ast.BinOp) bool {
	return op == ast.BinOpLt || op == ast.BinOpGt || op == ast.BinOpLe || op == ast.BinOpGe
}

// infixOp maps an infix-operator token to its BinOp and binding power. Higher
// power binds tighter; left-associative operators recurse at bp+1. This is HolyC's
// (not C's) precedence table: “ ` “/`<<`/`>>` are highest, then `* / %`, then the
// bitwise operators each on their own tier `&` > `^` > `|`, then `+ -`, then the
// relational and equality comparisons, then `&& ^^ ||`. So `a & b == c` parses as
// `(a & b) == c` and `a + b << c` as `a + (b << c)`.
func infixOp(k token.TokenKind) (ast.BinOp, int, bool) {
	switch k {
	case token.TokenKindOrOr:
		return ast.BinOpOr, 1, true
	case token.TokenKindCaretCaret:
		return ast.BinOpLogXor, 2, true
	case token.TokenKindAndAnd:
		return ast.BinOpAnd, 3, true
	case token.TokenKindEqEq:
		return ast.BinOpEq, 4, true
	case token.TokenKindNe:
		return ast.BinOpNe, 4, true
	case token.TokenKindLt:
		return ast.BinOpLt, 5, true
	case token.TokenKindGt:
		return ast.BinOpGt, 5, true
	case token.TokenKindLe:
		return ast.BinOpLe, 5, true
	case token.TokenKindGe:
		return ast.BinOpGe, 5, true
	case token.TokenKindPlus:
		return ast.BinOpAdd, 6, true
	case token.TokenKindMinus:
		return ast.BinOpSub, 6, true
	case token.TokenKindPipe:
		return ast.BinOpBitOr, 7, true
	case token.TokenKindCaret:
		return ast.BinOpBitXor, 8, true
	case token.TokenKindAmp:
		return ast.BinOpBitAnd, 9, true
	case token.TokenKindStar:
		return ast.BinOpMul, 10, true
	case token.TokenKindSlash:
		return ast.BinOpDiv, 10, true
	case token.TokenKindPercent:
		return ast.BinOpMod, 10, true
	case token.TokenKindShl:
		return ast.BinOpShl, 11, true
	case token.TokenKindShr:
		return ast.BinOpShr, 11, true
	case token.TokenKindBacktick:
		return ast.BinOpPow, 11, true
	}
	return 0, 0, false
}

// isRightAssoc reports whether a binary operator associates right-to-left.
// HolyC's “ ` “ exponentiation chains as base`(exp`exp), matching mathematical
// convention; every other binary operator here is left-associative.
func isRightAssoc(op ast.BinOp) bool { return op == ast.BinOpPow }

func prefixOp(k token.TokenKind) (ast.UnOp, bool) {
	switch k {
	case token.TokenKindNot:
		return ast.UnOpNot, true
	case token.TokenKindTilde:
		return ast.UnOpBitNot, true
	case token.TokenKindMinus:
		return ast.UnOpNeg, true
	case token.TokenKindPlus:
		return ast.UnOpPos, true
	case token.TokenKindStar:
		return ast.UnOpDeref, true
	case token.TokenKindAmp:
		return ast.UnOpAddrOf, true
	case token.TokenKindPlusPlus:
		return ast.UnOpPreInc, true
	case token.TokenKindMinusMinus:
		return ast.UnOpPreDec, true
	}
	return 0, false
}
