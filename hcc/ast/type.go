package ast

import "fmt"

// Type is a HolyC type: a PrimType for the scalar built-ins, or a pointer to one
// of the *…Type structs (PtrType, ArrayType, FuncPtrType, NamedType, ParamType,
// GenericType). Inspect one with a type switch; TypeString renders it for
// diagnostics. A nil Type is an expression sema has not yet typed.
//
// It is a defined type whose underlying type is the empty interface, so it holds
// any value and adds no compile-time guarantee that the value is really a type —
// the variant set is enforced by the type switches and convention, not by the
// compiler.
type Type any

func IsAggregate(ty Type) bool {
	switch ty.(type) {
	case *NamedType, *ArrayType:
		return true
	}
	return false
}

// TypeString renders a type for diagnostics. The type is a PrimType or one of
// the *…Type pointers; a nil type (not yet inferred by sema) renders as "?".
func TypeString(t Type) string {
	switch t := t.(type) {
	case nil:
		return "?"
	case PrimType:
		return t.String()
	case *NamedType:
		return t.Name
	case *PtrType:
		return TypeString(t.Elem) + "*"
	case *ArrayType:
		if t.Size == nil {
			return TypeString(t.Elem) + "[]"
		}
		return TypeString(t.Elem) + "[...]"
	case *FuncPtrType:
		s := TypeString(t.Ret) + " (*)("
		for i, p := range t.Params {
			if i > 0 {
				s += ", "
			}
			s += TypeString(p)
		}
		return s + ")"
	default:
		return fmt.Sprintf("%v", t)
	}
}

// PrimType is a built-in scalar type. HolyC's default integer is I64 and there
// is no F32.
type PrimType int

const (
	PrimTypeU0 PrimType = iota // void
	PrimTypeI0                 // void (signed sibling of U0; zero-size, behaves identically)
	PrimTypeI8
	PrimTypeU8
	PrimTypeI16
	PrimTypeU16
	PrimTypeI32
	PrimTypeU32
	PrimTypeI64
	PrimTypeU64
	PrimTypeF64
)

func (p PrimType) String() string {
	switch p {
	case PrimTypeU0:
		return "U0"
	case PrimTypeI0:
		return "I0"
	case PrimTypeI8:
		return "I8"
	case PrimTypeU8:
		return "U8"
	case PrimTypeI16:
		return "I16"
	case PrimTypeU16:
		return "U16"
	case PrimTypeI32:
		return "I32"
	case PrimTypeU32:
		return "U32"
	case PrimTypeI64:
		return "I64"
	case PrimTypeU64:
		return "U64"
	case PrimTypeF64:
		return "F64"
	default:
		panic("unknown PrimType")
	}
}

// ScanString sets p to the built-in scalar type spelled s (e.g. "I64"), or returns
// an error if s is not a built-in type name.
func (p *PrimType) ScanString(s string) error {
	switch s {
	case "U0":
		*p = PrimTypeU0
	case "I0":
		*p = PrimTypeI0
	case "I8":
		*p = PrimTypeI8
	case "U8":
		*p = PrimTypeU8
	case "I16":
		*p = PrimTypeI16
	case "U16":
		*p = PrimTypeU16
	case "I32":
		*p = PrimTypeI32
	case "U32":
		*p = PrimTypeU32
	case "I64":
		*p = PrimTypeI64
	case "U64":
		*p = PrimTypeU64
	case "F64":
		*p = PrimTypeF64
	default:
		return fmt.Errorf("invalid PrimType: %s", s)
	}
	return nil
}

// NamedType is a class or union type referenced by name.
type NamedType struct{ Name string }

// PtrType is `T *`.
type PtrType struct{ Elem Type }

// ArrayType is `T[n]`. Size is nil for an unsized array (`T[]`).
type ArrayType struct {
	Elem Type
	Size *Expr
}

// FuncPtrType is a function pointer `ret (*)(params...)`. It is an 8-byte scalar
// like any pointer; the signature drives call type-checking and arg classing.
type FuncPtrType struct {
	Ret    Type
	Params []Type
}
