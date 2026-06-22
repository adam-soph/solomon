package source

import "fmt"

// Span is a half-open span [Start, End) of byte offsets into the source, paired
// with the start position for diagnostics.
type Span struct {
	Start int
	End   int
	Pos   Pos
	// File indexes Program.Files: which source file this span came from. The
	// lexer leaves it 0 (the root/top-level source); the preprocessor stamps the
	// real id onto every token it emits from an #include frame.
	File int
}

// MakeSpan builds a span over [start, end) starting at pos. The File index
// defaults to 0 (the root source); the preprocessor overwrites it per include
// frame, so the lexer and ordinary callers need not supply it.
func MakeSpan(start, end int, pos Pos) Span {
	return Span{Start: start, End: end, Pos: pos}
}

func (s Span) String() string {
	return fmt.Sprintf("%d..%d@%s", s.Start, s.End, s.Pos)
}
