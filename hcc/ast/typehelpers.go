package ast

// Scalar-type predicates and the usual-arithmetic-conversion rule, shared by sema
// and the layout pass. HolyC is weakly typed: integers and pointers convert freely,
// every integer computation is done at I64 width, and a float operand makes the
// result F64.

// GeneratedFile is the Span.File sentinel for compiler-synthesized declarations
// that should bypass file-privacy checks. No real source file has this id, so
// privacy is enforced normally for everything the parser produces.
const GeneratedFile = -1

// IsVoid reports whether t is a zero-size void type. U0 and I0 are the unsigned
// and signed zero-width types; the sign is meaningless at zero bits, so they are
// interchangeable.
func IsVoid(t Type) bool { return t == PrimTypeU0 || t == PrimTypeI0 }

// decay applies array-to-pointer decay: an array type used as a value becomes a
// pointer to its element. Every other type is returned unchanged.
func decay(t Type) Type {
	if a, ok := t.(*ArrayType); ok {
		return &PtrType{Elem: a.Elem}
	}
	return t
}

// isInteger reports whether t is a built-in integer type (I8…U64).
func isInteger(t Type) bool {
	p, ok := t.(PrimType)
	if !ok {
		return false
	}
	switch p {
	case PrimTypeI8, PrimTypeU8, PrimTypeI16, PrimTypeU16,
		PrimTypeI32, PrimTypeU32, PrimTypeI64, PrimTypeU64:
		return true
	}
	return false
}

// isArithmetic reports whether t is a number: an integer type or F64.
func isArithmetic(t Type) bool {
	return isInteger(t) || t == PrimType(PrimTypeF64)
}

// isPointer reports whether t is a pointer-like type (a pointer, an array, or a
// function pointer). Apply decay first when a value context is meant.
func isPointer(t Type) bool {
	switch t.(type) {
	case *PtrType, *ArrayType, *FuncPtrType:
		return true
	}
	return false
}

// isScalar reports whether t is a single-word value: a number or a pointer.
func isScalar(t Type) bool {
	return isArithmetic(t) || isPointer(t)
}

// arithResult is the type of an arithmetic expression over a and b: F64 if either
// operand is F64, otherwise I64 (HolyC widens every integer computation to I64).
func arithResult(a, b Type) Type {
	if a == PrimType(PrimTypeF64) || b == PrimType(PrimTypeF64) {
		return PrimTypeF64
	}
	return PrimTypeI64
}

// typeEqual reports structural type equality. Named (class/union) types are
// nominal — equal only to the same name; pointers and function pointers compare
// component-wise; arrays compare element type and, when both sizes fold to a
// constant, their length.
func typeEqual(a, b Type) bool {
	switch av := a.(type) {
	case nil:
		return b == nil
	case PrimType:
		bv, ok := b.(PrimType)
		return ok && av == bv
	case *NamedType:
		bv, ok := b.(*NamedType)
		return ok && av.Name == bv.Name
	case *PtrType:
		bv, ok := b.(*PtrType)
		return ok && typeEqual(av.Elem, bv.Elem)
	case *ArrayType:
		bv, ok := b.(*ArrayType)
		if !ok || !typeEqual(av.Elem, bv.Elem) {
			return false
		}
		an, aerr := ConstEval(av.Size)
		bn, berr := ConstEval(bv.Size)
		if aerr == nil && berr == nil {
			return an == bn
		}
		return true // unsized or non-constant dimensions stay permissive
	case *FuncPtrType:
		bv, ok := b.(*FuncPtrType)
		if !ok || !typeEqual(av.Ret, bv.Ret) || len(av.Params) != len(bv.Params) {
			return false
		}
		for i := range av.Params {
			if !typeEqual(av.Params[i], bv.Params[i]) {
				return false
			}
		}
		return true
	}
	return false
}
