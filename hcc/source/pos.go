package source

import "fmt"

// Pos is a position in the source file. Both Line and Col are 1-based, matching
// what humans expect in error messages.
type Pos struct {
	Line uint32
	Col  uint32
}

// MakePos builds a position from a 1-based line and column.
func MakePos(line, col uint32) Pos {
	return Pos{Line: line, Col: col}
}

// String renders the position as "line:col" (used for both display and debug).
func (p Pos) String() string {
	return fmt.Sprintf("%d:%d", p.Line, p.Col)
}
