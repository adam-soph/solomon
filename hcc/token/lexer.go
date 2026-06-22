// The HolyC lexer: turns source text into a stream of Tokens.
//
// The lexer streams: it reads from an io.Reader through a bufio.Reader, pulling
// only what it needs (a few bytes of look-ahead plus the bytes of the token being
// built), so the whole input is never held in memory at once. All syntactically
// meaningful HolyC characters are ASCII; non-ASCII bytes may appear only inside
// string/char literals and comments, where they pass through untouched.

package token

import (
	"bufio"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/adam-soph/solomon/hcc/source"
)

// eof is the sentinel returned by the peek/bump cursor when the input is
// exhausted. Real bytes are 0–255, so -1 is unambiguous.
const eof = -1

// LexError is a lexical error with the location at which it occurred.
type LexError struct {
	Message string
	Pos     source.Pos
}

func (e *LexError) Error() string {
	return fmt.Sprintf("lex error at %s: %s", e.Pos, e.Message)
}

// Lexer is a pull-based source of tokens: call Next repeatedly until it returns a
// TokenKindEof token. It reads from its Reader lazily.
type Lexer struct {
	r    *bufio.Reader
	idx  int    // bytes consumed so far (the running byte offset, for spans)
	line uint32 // current 1-based line
	col  uint32 // current 1-based column
	// cur accumulates the bytes of the token currently being scanned; it is reset
	// at the start of each token (after trivia) so its contents are exactly the
	// token's source text.
	cur []byte
	// readErr holds the first non-EOF error returned by the underlying Reader, so
	// it can be surfaced rather than mistaken for end of input.
	readErr error
}

// NewLexer builds a lexer that reads HolyC source from r. The error return is
// reserved for input-setup failures so callers can adopt the fallible pattern
// now; the lexer reads lazily, so construction itself does not fail today.
func NewLexer(r io.Reader) (*Lexer, error) {
	return &Lexer{r: bufio.NewReader(r), line: 1, col: 1}, nil
}

// peekAt returns the byte at the given offset ahead of the cursor without
// consuming it, or eof. A non-EOF read error is recorded in readErr.
func (l *Lexer) peekAt(off int) int {
	b, err := l.r.Peek(off + 1)
	if err != nil && err != io.EOF {
		l.readErr = err
	}
	if len(b) > off {
		return int(b[off])
	}
	return eof
}

func (l *Lexer) peek() int  { return l.peekAt(0) }
func (l *Lexer) peek2() int { return l.peekAt(1) }
func (l *Lexer) peek3() int { return l.peekAt(2) }

// bump consumes one byte, updating position tracking and appending it to cur, and
// returns it (or eof at end / on a read error).
func (l *Lexer) bump() int {
	b, err := l.r.ReadByte()
	if err != nil {
		if err != io.EOF {
			l.readErr = err
		}
		return eof
	}
	l.idx++
	if b == '\n' {
		l.line++
		l.col = 1
	} else {
		l.col++
	}
	l.cur = append(l.cur, b)
	return int(b)
}

func (l *Lexer) pos() source.Pos { return source.MakePos(l.line, l.col) }

func (l *Lexer) span(start int, pos source.Pos) source.Span {
	return source.MakeSpan(start, l.idx, pos)
}

func (l *Lexer) errAt(pos source.Pos, msg string) error {
	return &LexError{Message: msg, Pos: pos}
}

// ---- main dispatch ----

// Next produces the next token. Once the input is exhausted this returns a
// TokenKindEof token and keeps returning it, so calling past the end is safe.
func (l *Lexer) Next() (Token, error) {
	if err := l.skipTrivia(); err != nil {
		return Token{}, err
	}
	if l.readErr != nil {
		return Token{}, l.readErr
	}

	l.cur = l.cur[:0]
	start := l.idx
	pos := l.pos()

	c := l.peek()
	switch {
	case c == eof:
		if l.readErr != nil {
			return Token{}, l.readErr
		}
		return l.tok(TokenKindEof, start, pos), nil
	case isIdentStart(c):
		return l.lexIdent(start, pos), nil
	case isDigit(c):
		return l.lexNumber(start, pos)
	case c == '"':
		return l.lexString(start, pos)
	case c == '\'':
		return l.lexChar(start, pos)
	default:
		return l.lexOperator(start, pos)
	}
}

func (l *Lexer) tok(kind TokenKind, start int, pos source.Pos) Token {
	return MakeToken(kind, l.span(start, pos))
}

// ---- trivia: whitespace and comments ----

func (l *Lexer) skipTrivia() error {
	for {
		c := l.peek()
		switch {
		case c == ' ' || c == '\t' || c == '\r' || c == '\n':
			l.bump()
		case c == '/' && l.peek2() == '/':
			// Line comment: consume to (but not past) end of line.
			for {
				c := l.peek()
				if c == eof || c == '\n' {
					break
				}
				l.bump()
			}
		case c == '/' && l.peek2() == '*':
			pos := l.pos()
			l.bump() // /
			l.bump() // *
			for {
				c := l.peek()
				if c == eof {
					return l.errAt(pos, "unterminated block comment")
				}
				if c == '*' && l.peek2() == '/' {
					l.bump() // *
					l.bump() // /
					break
				}
				l.bump()
			}
		default:
			return nil
		}
	}
}

// ---- identifiers & keywords ----

func (l *Lexer) lexIdent(start int, pos source.Pos) Token {
	for isIdentContinue(l.peek()) {
		l.bump()
	}
	text := string(l.cur)
	var kw Keyword
	if kw.ScanString(text) == nil {
		return MakeKeywordToken(kw, l.span(start, pos))
	}
	return MakeIdentToken(text, l.span(start, pos))
}

// ---- numbers ----

func (l *Lexer) lexNumber(start int, pos source.Pos) (Token, error) {
	// Radix-prefixed integers: 0x.. (hex). HolyC has no binary (0b) literals.
	if l.peek() == '0' {
		switch l.peek2() {
		case 'x', 'X':
			l.bump() // 0
			l.bump() // x
			return l.lexRadixInt(start, pos, 16, isHexDigit)
		}
	}

	// Decimal integer or float. Scan the integer part first.
	for isDigit(l.peek()) {
		l.bump()
	}

	isFloat := false

	// Fractional part: a '.' followed by a digit, so `1.foo` and `1..2` are not
	// mis-lexed as floats.
	if l.peek() == '.' && isDigit(l.peek2()) {
		isFloat = true
		l.bump() // .
		for isDigit(l.peek()) {
			l.bump()
		}
	}

	// Exponent: e/E with optional sign and at least one digit.
	if c := l.peek(); c == 'e' || c == 'E' {
		k := 1
		if c2 := l.peek2(); c2 == '+' || c2 == '-' {
			k = 2
		}
		if isDigit(l.peekAt(k)) {
			isFloat = true
			l.bump() // e
			if k == 2 {
				l.bump() // sign
			}
			for isDigit(l.peek()) {
				l.bump()
			}
		}
	}

	text := string(l.cur)
	switch {
	case isFloat:
		v, err := strconv.ParseFloat(text, 64)
		if err != nil {
			return Token{}, l.errAt(pos, fmt.Sprintf("invalid float literal `%s`", text))
		}
		return MakeFloatToken(v, l.span(start, pos)), nil
	case len(text) > 1 && text[0] == '0':
		// A leading `0` on a multi-digit integer means octal, as in C.
		v, ok := parseIntStr(text, 8)
		if !ok {
			return Token{}, l.errAt(pos, fmt.Sprintf("invalid octal literal `%s` (digits must be 0-7)", text))
		}
		return MakeIntToken(v, l.span(start, pos)), nil
	default:
		v, ok := parseIntStr(text, 10)
		if !ok {
			return Token{}, l.errAt(pos, fmt.Sprintf("integer literal `%s` out of range", text))
		}
		return MakeIntToken(v, l.span(start, pos)), nil
	}
}

func (l *Lexer) lexRadixInt(start int, pos source.Pos, radix int, isDigit func(int) bool) (Token, error) {
	prefixLen := len(l.cur) // the "0x" already consumed
	for isDigit(l.peek()) {
		l.bump()
	}
	if len(l.cur) == prefixLen {
		return Token{}, l.errAt(pos, "missing digits after radix prefix")
	}
	digits := string(l.cur[prefixLen:])
	v, ok := parseIntStr(digits, radix)
	if !ok {
		return Token{}, l.errAt(pos, "integer literal out of range")
	}
	return MakeIntToken(v, l.span(start, pos)), nil
}

// ---- string literals ----

func (l *Lexer) lexString(start int, pos source.Pos) (Token, error) {
	l.bump() // opening "
	var sb strings.Builder
	for {
		switch c := l.peek(); {
		case c == eof || c == '\n':
			return Token{}, l.errAt(pos, "unterminated string literal")
		case c == '"':
			l.bump()
			return MakeStrToken(sb.String(), l.span(start, pos)), nil
		case c == '\\':
			l.bump()
			ch, err := l.lexEscape(pos)
			if err != nil {
				return Token{}, err
			}
			sb.WriteRune(ch)
		default:
			sb.WriteRune(l.bumpChar())
		}
	}
}

// ---- character constants ----

// lexChar lexes a HolyC character constant, which may hold several characters
// packed little-endian into an I64. So 'A' == 0x41 and 'AB' == 0x4241.
func (l *Lexer) lexChar(start int, pos source.Pos) (Token, error) {
	l.bump() // opening '
	var value int64
	var count uint32
	for {
		switch c := l.peek(); {
		case c == eof || c == '\n':
			return Token{}, l.errAt(pos, "unterminated character constant")
		case c == '\'':
			l.bump()
			if count == 0 {
				return Token{}, l.errAt(pos, "empty character constant")
			}
			return MakeCharToken(value, l.span(start, pos)), nil
		case c == '\\':
			l.bump()
			ch, err := l.lexEscape(pos)
			if err != nil {
				return Token{}, err
			}
			if err := l.packChar(&value, &count, uint32(ch), pos); err != nil {
				return Token{}, err
			}
		default:
			ch := l.bumpChar()
			if err := l.packChar(&value, &count, uint32(ch), pos); err != nil {
				return Token{}, err
			}
		}
	}
}

func (l *Lexer) packChar(value *int64, count *uint32, ch uint32, pos source.Pos) error {
	if *count >= 8 {
		return l.errAt(pos, "character constant too long (max 8 bytes)")
	}
	if ch > 0xFF {
		return l.errAt(pos, "character constant byte out of range")
	}
	*value |= int64(ch) << (8 * *count)
	*count++
	return nil
}

// lexEscape consumes one escape sequence body and returns the resulting
// character. The backslash has already been eaten.
func (l *Lexer) lexEscape(pos source.Pos) (rune, error) {
	c := l.bump()
	if c == eof {
		return 0, l.errAt(pos, "unterminated escape sequence")
	}
	switch c {
	case 'n':
		return '\n', nil
	case 't':
		return '\t', nil
	case 'r':
		return '\r', nil
	case '0':
		return 0, nil
	case '\\':
		return '\\', nil
	case '\'':
		return '\'', nil
	case '"':
		return '"', nil
	case '`':
		return '`', nil
	case 'a':
		return '\a', nil // bell, 0x07
	case 'b':
		return '\b', nil // backspace, 0x08
	case 'f':
		return '\f', nil // form feed, 0x0C
	case 'v':
		return '\v', nil // vertical tab, 0x0B
	case 'x':
		// \xHH — one or two hex digits.
		val := 0
		n := 0
		for n < 2 && isHexDigit(l.peek()) {
			val = val*16 + hexVal(l.bump())
			n++
		}
		if n == 0 {
			return 0, l.errAt(pos, "expected hex digits after `\\x`")
		}
		return rune(val), nil
	default:
		return 0, l.errAt(pos, fmt.Sprintf("unknown escape sequence `\\%c`", rune(c)))
	}
}

// bumpChar consumes one UTF-8 encoded character at the cursor and returns it.
// Assumes a byte is available; invalid UTF-8 yields the replacement character.
func (l *Lexer) bumpChar() rune {
	b, _ := l.r.Peek(4) // up to the 4 bytes a UTF-8 rune can occupy
	r, size := utf8.DecodeRune(b)
	if size == 0 {
		size = 1
	}
	for i := 0; i < size; i++ {
		l.bump()
	}
	return r
}

// ---- operators & punctuation ----

func (l *Lexer) lexOperator(start int, pos source.Pos) (Token, error) {
	b := l.peek()
	b2 := l.peek2()
	b3 := l.peek3()

	// Maximal munch: try the longest operators first.
	var kind TokenKind
	switch b {
	case '+':
		switch b2 {
		case '+':
			kind = l.eat2(TokenKindPlusPlus)
		case '=':
			kind = l.eat2(TokenKindPlusEq)
		default:
			kind = l.eat1(TokenKindPlus)
		}
	case '-':
		switch b2 {
		case '-':
			kind = l.eat2(TokenKindMinusMinus)
		case '=':
			kind = l.eat2(TokenKindMinusEq)
		case '>':
			kind = l.eat2(TokenKindArrow)
		default:
			kind = l.eat1(TokenKindMinus)
		}
	case '*':
		if b2 == '=' {
			kind = l.eat2(TokenKindStarEq)
		} else {
			kind = l.eat1(TokenKindStar)
		}
	case '/':
		if b2 == '=' {
			kind = l.eat2(TokenKindSlashEq)
		} else {
			kind = l.eat1(TokenKindSlash)
		}
	case '%':
		if b2 == '=' {
			kind = l.eat2(TokenKindPercentEq)
		} else {
			kind = l.eat1(TokenKindPercent)
		}
	case '=':
		if b2 == '=' {
			kind = l.eat2(TokenKindEqEq)
		} else {
			kind = l.eat1(TokenKindEq)
		}
	case '!':
		if b2 == '=' {
			kind = l.eat2(TokenKindNe)
		} else {
			kind = l.eat1(TokenKindNot)
		}
	case '<':
		switch {
		case b2 == '<' && b3 == '=':
			kind = l.eat3(TokenKindShlEq)
		case b2 == '<':
			kind = l.eat2(TokenKindShl)
		case b2 == '=':
			kind = l.eat2(TokenKindLe)
		default:
			kind = l.eat1(TokenKindLt)
		}
	case '>':
		switch {
		case b2 == '>' && b3 == '=':
			kind = l.eat3(TokenKindShrEq)
		case b2 == '>':
			kind = l.eat2(TokenKindShr)
		case b2 == '=':
			kind = l.eat2(TokenKindGe)
		default:
			kind = l.eat1(TokenKindGt)
		}
	case '&':
		switch b2 {
		case '&':
			kind = l.eat2(TokenKindAndAnd)
		case '=':
			kind = l.eat2(TokenKindAmpEq)
		default:
			kind = l.eat1(TokenKindAmp)
		}
	case '|':
		switch b2 {
		case '|':
			kind = l.eat2(TokenKindOrOr)
		case '=':
			kind = l.eat2(TokenKindPipeEq)
		default:
			kind = l.eat1(TokenKindPipe)
		}
	case '^':
		switch b2 {
		case '=':
			kind = l.eat2(TokenKindCaretEq)
		case '^':
			kind = l.eat2(TokenKindCaretCaret)
		default:
			kind = l.eat1(TokenKindCaret)
		}
	case '~':
		kind = l.eat1(TokenKindTilde)
	case '.':
		if b2 == '.' && b3 == '.' {
			kind = l.eat3(TokenKindDotDotDot)
		} else {
			kind = l.eat1(TokenKindDot)
		}
	case ':':
		kind = l.eat1(TokenKindColon)
	case '(':
		kind = l.eat1(TokenKindLParen)
	case ')':
		kind = l.eat1(TokenKindRParen)
	case '{':
		kind = l.eat1(TokenKindLBrace)
	case '}':
		kind = l.eat1(TokenKindRBrace)
	case '[':
		kind = l.eat1(TokenKindLBracket)
	case ']':
		kind = l.eat1(TokenKindRBracket)
	case ',':
		kind = l.eat1(TokenKindComma)
	case ';':
		kind = l.eat1(TokenKindSemicolon)
	case '#':
		kind = l.eat1(TokenKindHash)
	case '`':
		kind = l.eat1(TokenKindBacktick)
	default:
		return Token{}, l.errAt(pos, fmt.Sprintf("unexpected character `%c`", rune(b)))
	}
	return l.tok(kind, start, pos), nil
}

func (l *Lexer) eat1(kind TokenKind) TokenKind { l.bump(); return kind }

func (l *Lexer) eat2(kind TokenKind) TokenKind { l.bump(); l.bump(); return kind }

func (l *Lexer) eat3(kind TokenKind) TokenKind { l.bump(); l.bump(); l.bump(); return kind }

// ---- byte classification ----

func isIdentStart(c int) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isIdentContinue(c int) bool { return isIdentStart(c) || isDigit(c) }

func isDigit(c int) bool { return c >= '0' && c <= '9' }

func isHexDigit(c int) bool {
	return isDigit(c) || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func hexVal(c int) int {
	switch {
	case c >= '0' && c <= '9':
		return c - '0'
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10
	default:
		return 0
	}
}

// parseIntStr parses an integer in the given radix into an int64. HolyC integers
// are 64-bit, so any 64-bit pattern is accepted: 0xFFFFFFFFFFFFFFFF wraps to -1,
// matching C-like signed/unsigned reinterpretation.
func parseIntStr(s string, radix int) (int64, bool) {
	if v, err := strconv.ParseInt(s, radix, 64); err == nil {
		return v, true
	}
	if v, err := strconv.ParseUint(s, radix, 64); err == nil {
		return int64(v), true
	}
	return 0, false
}
