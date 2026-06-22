package analysis

import (
	"testing"

	"github.com/adam-soph/solomon/hcc/source"
	"github.com/adam-soph/solomon/lsp/protocol"
)

func TestPositionRoundTrip(t *testing.T) {
	text := "I64 x;\nU8 *s = \"héllo\";\nx = 1;\n"
	m := NewMapper(text)

	// Offset 0 is the very start.
	if got := m.Position(0); got != (protocol.Position{Line: 0, Character: 0}) {
		t.Errorf("Position(0) = %+v", got)
	}
	// The 'x' on line 2 (the assignment) — offset of its line start + 0.
	xOff := len("I64 x;\n") + len("U8 *s = \"héllo\";\n")
	pos := m.Position(xOff)
	if pos.Line != 2 || pos.Character != 0 {
		t.Errorf("Position(xOff) = %+v, want line 2 char 0", pos)
	}
	// OffsetAt is the inverse.
	if got := m.OffsetAt(pos); got != xOff {
		t.Errorf("OffsetAt round trip = %d, want %d", got, xOff)
	}
}

func TestPositionUTF16AfterMultibyte(t *testing.T) {
	// "é" is two UTF-8 bytes but one UTF-16 unit, so the character column after it
	// must not count the extra byte.
	text := "x = \"é\"; // x\n"
	m := NewMapper(text)
	// Byte offset of the ';' after the closing quote.
	semi := len("x = \"é\";") - 1
	pos := m.Position(semi)
	// Characters before ';': x espace = espace " é " -> x,space,=,space,",é," = 7 UTF-16 units.
	if pos.Line != 0 || pos.Character != 7 {
		t.Errorf("Position(semi) = %+v, want line 0 char 7", pos)
	}
}

func TestFromSourcePos(t *testing.T) {
	text := "U0 Main()\n{\n  Print(\"hi\");\n}\n"
	m := NewMapper(text)
	// source.Pos is 1-based line, 1-based byte column. Line 3, col 3 -> the 'P'.
	pos := m.FromSourcePos(source.MakePos(3, 3))
	if pos.Line != 2 || pos.Character != 2 {
		t.Errorf("FromSourcePos(3,3) = %+v, want line 2 char 2", pos)
	}
}

func TestWordRangeUnderlinesIdentifier(t *testing.T) {
	text := "I64 total = 0;\n"
	m := NewMapper(text)
	// Offset inside "total".
	off := len("I64 to")
	rng := m.WordRange(off)
	if rng.Start.Character != 4 || rng.End.Character != 9 {
		t.Errorf("WordRange over 'total' = %+v, want chars 4..9", rng)
	}
	if got := m.WordAt(off); got != "total" {
		t.Errorf("WordAt = %q, want total", got)
	}
}

func TestWordRangeNonIdentifier(t *testing.T) {
	text := "a + b;\n"
	m := NewMapper(text)
	// Offset on the '+'.
	rng := m.WordRange(2)
	if rng.Start.Character != 2 || rng.End.Character != 3 {
		t.Errorf("WordRange over '+' = %+v, want a single-char range 2..3", rng)
	}
}
