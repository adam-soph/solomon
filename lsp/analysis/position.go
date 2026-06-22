package analysis

import (
	"sort"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/adam-soph/solomon/hcc/source"
	"github.com/adam-soph/solomon/lsp/protocol"
)

// Mapper converts between the compiler's positions (one-based line, one-based byte
// column, and absolute byte offsets) and LSP positions (zero-based line, zero-based
// UTF-16 code-unit character). It is built once per document revision from the
// document text and is read-only thereafter.
//
// The conversion has to honour UTF-16 because that is what LSP counts: a byte
// column is meaningless to the client. HolyC source is ASCII outside of string and
// comment bodies, so in practice the two usually coincide, but multi-byte runes in
// a string still have to map correctly or every position after them on the line
// drifts.
type Mapper struct {
	text string
	// lineStarts[i] is the byte offset at which line i (zero-based) begins. The
	// first entry is 0; a trailing entry one past the final newline lets the last
	// line resolve.
	lineStarts []int
}

// NewMapper indexes text's line boundaries for position conversion.
func NewMapper(text string) *Mapper {
	starts := []int{0}
	for i := 0; i < len(text); i++ {
		if text[i] == '\n' {
			starts = append(starts, i+1)
		}
	}
	return &Mapper{text: text, lineStarts: starts}
}

// Position converts an absolute byte offset into an LSP position. Offsets past the
// end clamp to the end of the document.
func (m *Mapper) Position(offset int) protocol.Position {
	if offset < 0 {
		offset = 0
	}
	if offset > len(m.text) {
		offset = len(m.text)
	}
	// Largest line whose start is <= offset.
	line := sort.Search(len(m.lineStarts), func(i int) bool {
		return m.lineStarts[i] > offset
	}) - 1
	if line < 0 {
		line = 0
	}
	char := utf16Len(m.text[m.lineStarts[line]:offset])
	return protocol.Position{Line: uint32(line), Character: uint32(char)}
}

// FromSourcePos converts a compiler position (one-based line/byte-column) to an LSP
// position via its byte offset.
func (m *Mapper) FromSourcePos(p source.Pos) protocol.Position {
	return m.Position(m.offsetOf(p))
}

// SpanRange converts a compiler span (byte offsets) to an LSP range.
func (m *Mapper) SpanRange(s source.Span) protocol.Range {
	return protocol.Range{Start: m.Position(s.Start), End: m.Position(s.End)}
}

// offsetOf turns a one-based line / one-based byte column into an absolute byte
// offset, clamping out-of-range positions to the document bounds.
func (m *Mapper) offsetOf(p source.Pos) int {
	if p.Line == 0 {
		return 0
	}
	line := int(p.Line) - 1
	if line >= len(m.lineStarts) {
		return len(m.text)
	}
	off := m.lineStarts[line]
	if p.Col > 0 {
		off += int(p.Col) - 1
	}
	if off > len(m.text) {
		off = len(m.text)
	}
	return off
}

// OffsetAt turns an incoming LSP position back into an absolute byte offset, the
// inverse of Position. Used to locate the word under the cursor for hover and
// completion. The character is interpreted as a UTF-16 offset within the line.
func (m *Mapper) OffsetAt(pos protocol.Position) int {
	line := int(pos.Line)
	if line >= len(m.lineStarts) {
		return len(m.text)
	}
	start := m.lineStarts[line]
	end := len(m.text)
	if line+1 < len(m.lineStarts) {
		end = m.lineStarts[line+1]
	}
	// Walk the line one rune at a time, accumulating UTF-16 units until we reach
	// the requested character.
	want := int(pos.Character)
	units := 0
	for off := start; off < end; {
		if units >= want {
			return off
		}
		r, size := utf8.DecodeRuneInString(m.text[off:])
		if r == utf8.RuneError && size <= 1 {
			size = 1
			units++
		} else {
			units += runeUTF16Len(r)
		}
		off += size
	}
	return end
}

// WordRange returns the range of the identifier surrounding offset, or a
// single-character range when offset does not sit on an identifier (so a
// diagnostic still has somewhere to anchor). Used to give point-shaped compiler
// errors a visible underline.
func (m *Mapper) WordRange(offset int) protocol.Range {
	s, e := m.WordBounds(offset)
	if s == e {
		// Not on a word: underline one character (or a zero-width caret at EOF).
		end := offset
		if end < len(m.text) {
			end++
		}
		return protocol.Range{Start: m.Position(offset), End: m.Position(end)}
	}
	return protocol.Range{Start: m.Position(s), End: m.Position(e)}
}

// WordBounds returns the [start, end) byte offsets of the identifier covering
// offset, or (offset, offset) if none. An offset one past the end of a word still
// counts as inside it, which matches where the cursor sits after typing a name.
func (m *Mapper) WordBounds(offset int) (int, int) {
	if offset < 0 {
		offset = 0
	}
	if offset > len(m.text) {
		offset = len(m.text)
	}
	start := offset
	for start > 0 && isIdentByte(m.text[start-1]) {
		start--
	}
	end := offset
	for end < len(m.text) && isIdentByte(m.text[end]) {
		end++
	}
	return start, end
}

// WordAt returns the identifier text covering offset, or "".
func (m *Mapper) WordAt(offset int) string {
	s, e := m.WordBounds(offset)
	return m.text[s:e]
}

// isIdentByte reports whether b can appear in a HolyC identifier. Matches the
// lexer's isIdentContinue (ASCII letters, digits, underscore).
func isIdentByte(b byte) bool {
	return b == '_' ||
		(b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9')
}

// utf16Len counts the UTF-16 code units in s.
func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		n += runeUTF16Len(r)
	}
	return n
}

// runeUTF16Len is the number of UTF-16 code units r encodes to (1, or 2 for
// astral-plane runes).
func runeUTF16Len(r rune) int {
	if r > 0xFFFF || utf16.IsSurrogate(r) {
		return 2
	}
	return 1
}
