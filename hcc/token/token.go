// Token definitions for the HolyC lexer.

package token

import (
	"fmt"

	"github.com/adam-soph/solomon/hcc/source"
)

// Keyword is a HolyC keyword — a reserved word or built-in type name. The lexer
// recognises keywords directly (Keyword.ScanString), so the parser never
// string-compares identifiers. The zero value is not a keyword.
type Keyword uint8

const (
	// Built-in types. HolyC's default integer is I64 and there is no F32.
	KeywordU0 Keyword = iota + 1
	KeywordI0
	KeywordI8
	KeywordU8
	KeywordI16
	KeywordU16
	KeywordI32
	KeywordU32
	KeywordI64
	KeywordU64
	KeywordF64

	// Control flow.
	KeywordIf
	KeywordElse
	KeywordWhile
	KeywordDo
	KeywordFor
	KeywordSwitch
	KeywordSubSwitch
	KeywordCase
	KeywordDefault
	KeywordBreak
	KeywordReturn
	KeywordGoto
	KeywordLock

	// Aggregates / declarations.
	KeywordClass
	KeywordUnion
	KeywordPublic
	KeywordSizeof
	KeywordOffset

	// Exceptions.
	KeywordTry
	KeywordCatch
	KeywordThrow

	// Switch-range markers (start: ... end: inside a switch [...]).
	KeywordStart
	KeywordEnd

	// Reserved HolyC keywords: lexed so they stay reserved words (using one as an
	// identifier is rejected, matching TempleOS), but the feature behind each is
	// not yet implemented — none is matched by the parser. Drop one from ScanString
	// to free the spelling as an ordinary identifier.
	KeywordExtern
	KeywordImport
	KeywordReg
	KeywordNoReg
	KeywordLastclass
	KeywordNoWarn
	KeywordAsm
)

// String returns the keyword's canonical spelling (e.g. KeywordIf -> "if").
func (k Keyword) String() string {
	switch k {
	case KeywordU0:
		return "U0"
	case KeywordI0:
		return "I0"
	case KeywordI8:
		return "I8"
	case KeywordU8:
		return "U8"
	case KeywordI16:
		return "I16"
	case KeywordU16:
		return "U16"
	case KeywordI32:
		return "I32"
	case KeywordU32:
		return "U32"
	case KeywordI64:
		return "I64"
	case KeywordU64:
		return "U64"
	case KeywordF64:
		return "F64"
	case KeywordIf:
		return "if"
	case KeywordElse:
		return "else"
	case KeywordWhile:
		return "while"
	case KeywordDo:
		return "do"
	case KeywordFor:
		return "for"
	case KeywordSwitch:
		return "switch"
	case KeywordSubSwitch:
		return "sub_switch"
	case KeywordCase:
		return "case"
	case KeywordDefault:
		return "default"
	case KeywordBreak:
		return "break"
	case KeywordReturn:
		return "return"
	case KeywordGoto:
		return "goto"
	case KeywordLock:
		return "lock"
	case KeywordClass:
		return "class"
	case KeywordUnion:
		return "union"
	case KeywordPublic:
		return "public"
	case KeywordSizeof:
		return "sizeof"
	case KeywordOffset:
		return "offset"
	case KeywordTry:
		return "try"
	case KeywordCatch:
		return "catch"
	case KeywordThrow:
		return "throw"
	case KeywordStart:
		return "start"
	case KeywordEnd:
		return "end"
	case KeywordExtern:
		return "extern"
	case KeywordImport:
		return "import"
	case KeywordReg:
		return "reg"
	case KeywordNoReg:
		return "noreg"
	case KeywordLastclass:
		return "lastclass"
	case KeywordNoWarn:
		return "no_warn"
	case KeywordAsm:
		return "asm"
	default:
		panic("unknown Keyword")
	}
}

// ScanString sets k to the keyword spelled s and returns nil, or returns an error
// if s is not a reserved word. Case-sensitive.
func (k *Keyword) ScanString(s string) error {
	switch s {
	case "U0":
		*k = KeywordU0
	case "I0":
		*k = KeywordI0
	case "I8":
		*k = KeywordI8
	case "U8":
		*k = KeywordU8
	case "I16":
		*k = KeywordI16
	case "U16":
		*k = KeywordU16
	case "I32":
		*k = KeywordI32
	case "U32":
		*k = KeywordU32
	case "I64":
		*k = KeywordI64
	case "U64":
		*k = KeywordU64
	case "F64":
		*k = KeywordF64
	case "if":
		*k = KeywordIf
	case "else":
		*k = KeywordElse
	case "while":
		*k = KeywordWhile
	case "do":
		*k = KeywordDo
	case "for":
		*k = KeywordFor
	case "switch":
		*k = KeywordSwitch
	case "sub_switch":
		*k = KeywordSubSwitch
	case "case":
		*k = KeywordCase
	case "default":
		*k = KeywordDefault
	case "break":
		*k = KeywordBreak
	case "return":
		*k = KeywordReturn
	case "goto":
		*k = KeywordGoto
	case "lock":
		*k = KeywordLock
	case "class":
		*k = KeywordClass
	case "union":
		*k = KeywordUnion
	case "public":
		*k = KeywordPublic
	case "sizeof":
		*k = KeywordSizeof
	case "offset":
		*k = KeywordOffset
	case "try":
		*k = KeywordTry
	case "catch":
		*k = KeywordCatch
	case "throw":
		*k = KeywordThrow
	case "start":
		*k = KeywordStart
	case "end":
		*k = KeywordEnd
	case "extern":
		*k = KeywordExtern
	case "import":
		*k = KeywordImport
	case "reg":
		*k = KeywordReg
	case "noreg":
		*k = KeywordNoReg
	case "lastclass":
		*k = KeywordLastclass
	case "no_warn":
		*k = KeywordNoWarn
	case "asm":
		*k = KeywordAsm
	default:
		return fmt.Errorf("invalid Keyword: %s", s)
	}
	return nil
}

// IsType reports whether the keyword names a built-in type. This lets the parser
// tell declarations from expression statements.
func (k Keyword) IsType() bool {
	switch k {
	case KeywordU0, KeywordI0, KeywordI8, KeywordU8, KeywordI16, KeywordU16,
		KeywordI32, KeywordU32, KeywordI64, KeywordU64, KeywordF64:
		return true
	default:
		return false
	}
}

// TokenKind is the kind of a token. Literals carry their decoded value in the
// Token's payload fields (Int/Float/Str/Keyword); operators and punctuation each
// get their own value, so the parser can match on a token's Kind without
// re-inspecting the source text. A literal's decoded payload lives in dedicated
// Token fields keyed by the Kind — see Token.
type TokenKind uint8

const (
	// ---- Literals & names ----

	// TokenKindInt is an integer literal (decimal, 0x hex, or 0b binary), already
	// parsed. Value in Token.Int.
	TokenKindInt TokenKind = iota
	// TokenKindFloat is a floating-point literal (HolyC only has F64). Value in
	// Token.Float.
	TokenKindFloat
	// TokenKindStr is a string literal with escapes already resolved. Value in
	// Token.Str.
	TokenKindStr
	// TokenKindChar is a character constant, stored as an int64 in Token.Int.
	// HolyC packs up to 8 chars little-endian into an I64, e.g. 'AB' == 0x4241.
	TokenKindChar
	// TokenKindIdent is an identifier (not a keyword). Text in Token.Str.
	TokenKindIdent
	// TokenKindKeyword is a reserved word or built-in type name. Value in
	// Token.Keyword.
	TokenKindKeyword

	// ---- Arithmetic ----
	TokenKindPlus    // +
	TokenKindMinus   // -
	TokenKindStar    // *
	TokenKindSlash   // /
	TokenKindPercent // %

	// ---- Assignment (compound and simple) ----
	TokenKindEq        // =
	TokenKindPlusEq    // +=
	TokenKindMinusEq   // -=
	TokenKindStarEq    // *=
	TokenKindSlashEq   // /=
	TokenKindPercentEq // %=
	TokenKindAmpEq     // &=
	TokenKindPipeEq    // |=
	TokenKindCaretEq   // ^=
	TokenKindShlEq     // <<=
	TokenKindShrEq     // >>=

	// ---- Increment / decrement ----
	TokenKindPlusPlus   // ++
	TokenKindMinusMinus // --

	// ---- Comparison ----
	TokenKindEqEq // ==
	TokenKindNe   // !=
	TokenKindLt   // <
	TokenKindGt   // >
	TokenKindLe   // <=
	TokenKindGe   // >=

	// ---- Logical ----
	TokenKindAndAnd     // &&
	TokenKindOrOr       // ||
	TokenKindCaretCaret // ^^   (logical XOR)
	TokenKindNot        // !

	// ---- Bitwise ----
	TokenKindAmp   // &
	TokenKindPipe  // |
	TokenKindCaret // ^
	TokenKindTilde // ~
	TokenKindShl   // <<
	TokenKindShr   // >>

	// ---- Punctuation ----
	TokenKindLParen     // (
	TokenKindRParen     // )
	TokenKindLBrace     // {
	TokenKindRBrace     // }
	TokenKindLBracket   // [
	TokenKindRBracket   // ]
	TokenKindComma      // ,
	TokenKindSemicolon  // ;
	TokenKindDot        // .
	TokenKindArrow      // ->
	TokenKindColon      // :
	TokenKindDotDotDot  // ...   (varargs / case ranges)
	TokenKindHash       // #     (preprocessor directives: #include, #define, ...)
	TokenKindBacktick   // `

	// TokenKindEof marks end of input. Always the last token.
	TokenKindEof
)

// String returns a readable spelling of the token kind for diagnostics — a
// descriptive name for the literal/name kinds, and the source symbol for operators
// and punctuation.
func (k TokenKind) String() string {
	switch k {
	case TokenKindInt:
		return "integer"
	case TokenKindFloat:
		return "float"
	case TokenKindStr:
		return "string"
	case TokenKindChar:
		return "char"
	case TokenKindIdent:
		return "identifier"
	case TokenKindKeyword:
		return "keyword"

	case TokenKindPlus:
		return "+"
	case TokenKindMinus:
		return "-"
	case TokenKindStar:
		return "*"
	case TokenKindSlash:
		return "/"
	case TokenKindPercent:
		return "%"

	case TokenKindEq:
		return "="
	case TokenKindPlusEq:
		return "+="
	case TokenKindMinusEq:
		return "-="
	case TokenKindStarEq:
		return "*="
	case TokenKindSlashEq:
		return "/="
	case TokenKindPercentEq:
		return "%="
	case TokenKindAmpEq:
		return "&="
	case TokenKindPipeEq:
		return "|="
	case TokenKindCaretEq:
		return "^="
	case TokenKindShlEq:
		return "<<="
	case TokenKindShrEq:
		return ">>="

	case TokenKindPlusPlus:
		return "++"
	case TokenKindMinusMinus:
		return "--"

	case TokenKindEqEq:
		return "=="
	case TokenKindNe:
		return "!="
	case TokenKindLt:
		return "<"
	case TokenKindGt:
		return ">"
	case TokenKindLe:
		return "<="
	case TokenKindGe:
		return ">="

	case TokenKindAndAnd:
		return "&&"
	case TokenKindOrOr:
		return "||"
	case TokenKindCaretCaret:
		return "^^"
	case TokenKindNot:
		return "!"

	case TokenKindAmp:
		return "&"
	case TokenKindPipe:
		return "|"
	case TokenKindCaret:
		return "^"
	case TokenKindTilde:
		return "~"
	case TokenKindShl:
		return "<<"
	case TokenKindShr:
		return ">>"

	case TokenKindLParen:
		return "("
	case TokenKindRParen:
		return ")"
	case TokenKindLBrace:
		return "{"
	case TokenKindRBrace:
		return "}"
	case TokenKindLBracket:
		return "["
	case TokenKindRBracket:
		return "]"
	case TokenKindComma:
		return ","
	case TokenKindSemicolon:
		return ";"
	case TokenKindDot:
		return "."
	case TokenKindArrow:
		return "->"
	case TokenKindColon:
		return ":"
	case TokenKindDotDotDot:
		return "..."
	case TokenKindHash:
		return "#"
	case TokenKindBacktick:
		return "`"

	case TokenKindEof:
		return "EOF"
	default:
		panic("unknown TokenKind")
	}
}

// Token is a lexed token: its kind, the decoded payload for literal kinds, and
// where it came from.
type Token struct {
	Kind TokenKind
	// Int holds the value for TokenKindInt and TokenKindChar.
	Int int64
	// Float holds the value for TokenKindFloat.
	Float float64
	// Str holds the text for TokenKindStr and TokenKindIdent.
	Str string
	// Keyword holds the keyword for TokenKindKeyword.
	Keyword Keyword
	Span    source.Span
}

// MakeToken builds a token with no decoded payload (operators, punctuation, EOF).
func MakeToken(kind TokenKind, span source.Span) Token {
	return Token{Kind: kind, Span: span}
}

// MakeIntToken builds an integer-literal token (TokenKindInt).
func MakeIntToken(value int64, span source.Span) Token {
	return Token{Kind: TokenKindInt, Int: value, Span: span}
}

// MakeFloatToken builds a floating-point-literal token (TokenKindFloat).
func MakeFloatToken(value float64, span source.Span) Token {
	return Token{Kind: TokenKindFloat, Float: value, Span: span}
}

// MakeStrToken builds a string-literal token (TokenKindStr) with escapes resolved.
func MakeStrToken(value string, span source.Span) Token {
	return Token{Kind: TokenKindStr, Str: value, Span: span}
}

// MakeCharToken builds a character-constant token (TokenKindChar), packed into an int64.
func MakeCharToken(value int64, span source.Span) Token {
	return Token{Kind: TokenKindChar, Int: value, Span: span}
}

// MakeIdentToken builds an identifier token (TokenKindIdent).
func MakeIdentToken(name string, span source.Span) Token {
	return Token{Kind: TokenKindIdent, Str: name, Span: span}
}

// MakeKeywordToken builds a keyword token (TokenKindKeyword).
func MakeKeywordToken(kw Keyword, span source.Span) Token {
	return Token{Kind: TokenKindKeyword, Keyword: kw, Span: span}
}

// String renders a token with its decoded payload, for debugging.
func (t Token) String() string {
	switch t.Kind {
	case TokenKindInt:
		return fmt.Sprintf("Int(%d)", t.Int)
	case TokenKindFloat:
		return fmt.Sprintf("Float(%g)", t.Float)
	case TokenKindStr:
		return fmt.Sprintf("Str(%q)", t.Str)
	case TokenKindChar:
		return fmt.Sprintf("Char(%d)", t.Int)
	case TokenKindIdent:
		return fmt.Sprintf("Ident(%q)", t.Str)
	case TokenKindKeyword:
		return fmt.Sprintf("Keyword(%s)", t.Keyword)
	default:
		return t.Kind.String()
	}
}
