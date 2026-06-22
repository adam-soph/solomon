package ast

// b2i maps a boolean to the HolyC integer truth value (1 or 0). Used by the
// constant-expression evaluator for relational and logical operators.
func b2i(b bool) int64 {
	if b {
		return 1
	}
	return 0
}
