// Computes the in-memory size, alignment, and field offsets of every
// class/union, driven by a Layouter.
//
// Compute is a standalone pass. Semantic analysis runs it and folds its errors in;
// the backends consume its results. The layout model is natural alignment with
// padding, matching the x86-64 C ABI:
//   - Scalar alignments equal their sizes: I8=1, I16=2, I32=4, and
//     I64/U64/F64/pointer=8.
//   - Each field is placed at the next offset that is a multiple of its alignment,
//     inserting padding as needed.
//   - A class's alignment is the maximum of its fields' alignments; its size is
//     rounded up to that alignment so arrays of it stay aligned.
//   - A union places every field at offset 0; its size is the largest field,
//     rounded up to the maximum alignment.
//   - A base class is laid out as a subobject at offset 0, before derived fields.
//
// The whole rule lives in alignOfScalar and roundUp; switching to a packed layout
// (alignment 1) is a one-line change. This file also owns the constant-expression
// evaluator (ConstEval/ConstEvalIn) and scalarSize, which the mono pass reuses.

package ast

import (
	"errors"
	"fmt"

	"github.com/adam-soph/solomon/hcc/source"
)

// LayoutError is an error discovered while computing layouts (a cyclic by-value
// type, a non-constant or negative field array size). Like the other pass errors
// it carries a source position and is type-testable.
type LayoutError struct {
	Message string
	Pos     source.Pos
}

func (e *LayoutError) Error() string {
	return fmt.Sprintf("layout error at %s: %s", e.Pos, e.Message)
}

// FieldLayout is the layout of one field within an aggregate.
type FieldLayout struct {
	Name   string
	Ty     Type
	Offset uint64
	Size   uint64
}

// AggLayout is the computed layout of a class or union.
type AggLayout struct {
	Size    uint64
	Align   uint64
	IsUnion bool
	// Fields are in offset order, including any inherited from base classes.
	Fields []FieldLayout
}

func (l *AggLayout) field(name string) *FieldLayout {
	for i := range l.Fields {
		if l.Fields[i].Name == name {
			return &l.Fields[i]
		}
	}
	return nil
}

// FieldOffsetSize returns the (offset, size) of a field by name.
func (l *AggLayout) FieldOffsetSize(name string) (offset, size uint64, ok bool) {
	if f := l.field(name); f != nil {
		return f.Offset, f.Size, true
	}
	return 0, 0, false
}

// Layouts holds the layouts of all aggregate types in a program, plus size and
// alignment queries for arbitrary types.
type Layouts struct {
	classes map[string]*AggLayout
}

// EmptyLayouts returns an empty layout table.
func EmptyLayouts() *Layouts {
	return &Layouts{classes: map[string]*AggLayout{}}
}

// Get returns the layout of a named class/union, if known.
func (ls *Layouts) Get(name string) (*AggLayout, bool) {
	l, ok := ls.classes[name]
	return l, ok
}

// SizeOf is the size in bytes of a type. Unknown class types report 0.
func (ls *Layouts) SizeOf(ty Type) uint64 {
	switch t := ty.(type) {
	case *NamedType:
		if l, ok := ls.classes[t.Name]; ok {
			return l.Size
		}
		return 0
	case *ArrayType:
		if t.Size == nil {
			return 0
		}
		count := uint64(0)
		if v, err := ConstEvalIn(t.Size, ls); err == nil && v > 0 {
			count = uint64(v)
		}
		return ls.StrideOf(t.Elem) * count
	default:
		if s, ok := scalarSize(ty); ok {
			return s
		}
		return 0
	}
}

// AlignOf is the alignment in bytes of a type.
func (ls *Layouts) AlignOf(ty Type) uint64 {
	switch t := ty.(type) {
	case *NamedType:
		if l, ok := ls.classes[t.Name]; ok {
			return l.Align
		}
		return 1
	case *ArrayType:
		return ls.AlignOf(t.Elem)
	default:
		return alignOfScalar(ty)
	}
}

// StrideOf is the per-element stride of ty as an array element: its size padded up
// to its alignment.
func (ls *Layouts) StrideOf(ty Type) uint64 {
	return roundUp(ls.SizeOf(ty), ls.AlignOf(ty))
}

// OffsetOf is the byte offset of field within class, if both exist.
func (ls *Layouts) OffsetOf(class, field string) (uint64, bool) {
	if l, ok := ls.classes[class]; ok {
		if f := l.field(field); f != nil {
			return f.Offset, true
		}
	}
	return 0, false
}

// NestedOffsetOf is the byte offset of a possibly nested member path within class.
// Returns false if any class or field along the path is unknown, or if a non-final
// field is not itself a class or union.
func (ls *Layouts) NestedOffsetOf(class string, path []string) (uint64, bool) {
	current := class
	var total uint64
	for i, field := range path {
		l, ok := ls.classes[current]
		if !ok {
			return 0, false
		}
		f := l.field(field)
		if f == nil {
			return 0, false
		}
		total += f.Offset
		if i+1 < len(path) {
			n, ok := f.Ty.(*NamedType)
			if !ok {
				return 0, false
			}
			current = n.Name
		}
	}
	return total, true
}

// classDefRef pairs a class definition with the position of its definition, for
// base-class and cycle errors.
type classDefRef struct {
	def *ClassDef
	pos source.Pos
}

// layouter is the layout pass; the package-level Layout function is its single
// public entry point. It populates the program's layout table and reports any
// errors (cyclic by-value types or non-constant/negative field array sizes). The
// table is still populated on error, with best-effort sizes, so callers can keep
// going.
type layouter struct {
	defs     map[string]classDefRef
	out      *Layouts
	visiting map[string]struct{} // classes currently being laid out, for cycle detection
	errors   []LayoutError
}

// newLayouter builds a fresh layout pass.
func newLayouter() *layouter { return &layouter{} }

// Layout computes the in-memory layout of every class and union in prog and
// stores it on prog.Layouts. It returns a non-nil error if any layout is invalid
// (a cyclic by-value type, or a non-constant/negative field array size); the
// table is still populated (best-effort sizes) even then. It is the single public
// entry point for the layout pass.
func Layout(prog *Program) error {
	errs := newLayouter().compute(prog)
	if len(errs) == 0 {
		return nil
	}
	wrapped := make([]error, len(errs))
	for i := range errs {
		wrapped[i] = &errs[i]
	}
	return errors.Join(wrapped...)
}

func (l *layouter) compute(prog *Program) []LayoutError {
	l.defs = map[string]classDefRef{}
	l.out = EmptyLayouts()
	l.visiting = map[string]struct{}{}
	l.errors = nil
	for _, item := range prog.Items {
		if c, ok := item.Kind.(*ClassDef); ok {
			// On a duplicate definition, keep the first; sema already reports it.
			if _, exists := l.defs[c.Name]; !exists {
				l.defs[c.Name] = classDefRef{def: c, pos: item.Span.Pos}
			}
		}
	}
	names := make([]string, 0, len(l.defs))
	for n := range l.defs {
		names = append(names, n)
	}
	for _, name := range names {
		l.classLayout(name)
	}
	prog.Layouts = l.out
	return l.errors
}

// classLayout lays out a class and memoises the result, returning (size, align).
func (l *layouter) classLayout(name string) (uint64, uint64) {
	if lay, ok := l.out.classes[name]; ok {
		return lay.Size, lay.Align
	}
	ref, ok := l.defs[name]
	if !ok {
		// Unknown type. Sema reports this, so treat it as zero-size here.
		return 0, 1
	}
	if _, visiting := l.visiting[name]; visiting {
		l.errors = append(l.errors, LayoutError{
			Message: fmt.Sprintf("type `%s` has an infinite size (cycle through itself)", name),
			Pos:     ref.pos,
		})
		return 0, 1
	}
	l.visiting[name] = struct{}{}
	def := ref.def

	var fields []FieldLayout
	var offset uint64
	maxAlign := uint64(1)

	// A base class is a subobject at offset 0; its fields are inherited.
	if def.Base != "" {
		bsize, balign := l.classLayout(def.Base)
		if balign > maxAlign {
			maxAlign = balign
		}
		if bl, ok := l.out.classes[def.Base]; ok {
			fields = append(fields, bl.Fields...)
		}
		offset = bsize
	}

	for _, f := range def.Fields {
		a := l.typeAlign(f.Ty)
		s := l.typeSize(f.Ty, f.Span.Pos)
		if a > maxAlign {
			maxAlign = a
		}
		var fieldOffset uint64
		if !def.IsUnion {
			fieldOffset = roundUp(offset, a)
		}
		fields = append(fields, FieldLayout{Name: f.Name, Ty: f.Ty, Offset: fieldOffset, Size: s})
		// An anonymous embedded union promotes its members into this class at the
		// union's offset, so obj.member resolves to the correct slot.
		if isAnonField(f.Name) {
			if inner, ok := f.Ty.(*NamedType); ok {
				l.classLayout(inner.Name)
				if innerLayout, ok := l.out.classes[inner.Name]; ok {
					for _, mf := range innerLayout.Fields {
						fields = append(fields, FieldLayout{
							Name:   mf.Name,
							Ty:     mf.Ty,
							Offset: fieldOffset + mf.Offset,
							Size:   mf.Size,
						})
					}
				}
			}
		}
		if def.IsUnion {
			if s > offset {
				offset = s
			}
		} else {
			offset = fieldOffset + s
		}
	}

	size := roundUp(offset, maxAlign)
	delete(l.visiting, name)
	l.out.classes[name] = &AggLayout{Size: size, Align: maxAlign, IsUnion: def.IsUnion, Fields: fields}
	return size, maxAlign
}

func (l *layouter) typeAlign(ty Type) uint64 {
	switch t := ty.(type) {
	case *NamedType:
		_, align := l.classLayout(t.Name)
		return align
	case *ArrayType:
		return l.typeAlign(t.Elem)
	default:
		return alignOfScalar(ty)
	}
}

func (l *layouter) typeSize(ty Type, pos source.Pos) uint64 {
	switch t := ty.(type) {
	case *NamedType:
		size, _ := l.classLayout(t.Name)
		return size
	case *ArrayType:
		if t.Size == nil {
			return 0
		}
		stride := roundUp(l.typeSize(t.Elem, pos), l.typeAlign(t.Elem))
		// A sizeof(aggregate) in the dimension (e.g. U8 buf[sizeof(Other)]) is a
		// compile-time constant, but folding it needs that aggregate's size, so force
		// each referenced class first; then fold the dimension against the layouts so
		// far.
		var referenced []string
		collectSizeofAggregates(t.Size, &referenced)
		for _, name := range referenced {
			l.classLayout(name)
		}
		v, err := ConstEvalIn(t.Size, l.out)
		if err != nil {
			if le, ok := err.(*LayoutError); ok {
				l.errors = append(l.errors, *le)
			} else {
				l.errors = append(l.errors, LayoutError{Message: err.Error(), Pos: t.Size.Span.Pos})
			}
			return 0
		}
		if v < 0 {
			l.errors = append(l.errors, LayoutError{Message: "array size cannot be negative", Pos: t.Size.Span.Pos})
			return 0
		}
		return stride * uint64(v)
	default:
		if s, ok := scalarSize(ty); ok {
			return s
		}
		return 0
	}
}

// collectSizeofAggregates collects the base named aggregate of every
// sizeof(non-scalar) in e, so the layout pass can force those classes before
// folding e as an array dimension. Pointers are skipped (a pointer's size never
// depends on its pointee's layout).
func collectSizeofAggregates(e *Expr, out *[]string) {
	switch k := e.Kind.(type) {
	case *SizeofExpr:
		if k.Type != nil {
			if _, ok := scalarSize(k.Type); !ok {
				if n, ok := baseNamedType(k.Type); ok {
					*out = append(*out, n)
				}
			}
		}
	case *UnaryExpr:
		collectSizeofAggregates(k.Expr, out)
	case *CastExpr:
		collectSizeofAggregates(k.Expr, out)
	case *BinaryExpr:
		collectSizeofAggregates(k.Lhs, out)
		collectSizeofAggregates(k.Rhs, out)
	}
}

// baseNamedType is the base named type of t, peeling only array wrappers
// (Box[3] -> Box). A pointer stops the peel: its size is fixed regardless of the
// pointee.
func baseNamedType(t Type) (string, bool) {
	switch t := t.(type) {
	case *NamedType:
		return t.Name, true
	case *ArrayType:
		return baseNamedType(t.Elem)
	default:
		return "", false
	}
}

// ---- scalar sizes & alignment (the layout rule lives here) ----

// scalarSize is the byte size of a non-aggregate type, or false for class/array
// types. Generics are monomorphized away before this runs, so they fall to the
// false case rather than panicking.
func scalarSize(ty Type) (uint64, bool) {
	switch t := ty.(type) {
	case PrimType:
		switch t {
		case PrimTypeU0, PrimTypeI0:
			return 0, true
		case PrimTypeI8, PrimTypeU8:
			return 1, true
		case PrimTypeI16, PrimTypeU16:
			return 2, true
		case PrimTypeI32, PrimTypeU32:
			return 4, true
		case PrimTypeI64, PrimTypeU64, PrimTypeF64:
			return 8, true
		}
		return 0, false
	case *PtrType, *FuncPtrType:
		return 8, true
	default:
		return 0, false // *NamedType, *ArrayType, *ParamType, *GenericType
	}
}

// alignOfScalar is the alignment of a scalar type (natural alignment: equal to its
// size, minimum 1). Aggregates derive theirs from their fields.
func alignOfScalar(ty Type) uint64 {
	if s, ok := scalarSize(ty); ok && s >= 1 {
		return s
	}
	return 1
}

func roundUp(value, align uint64) uint64 {
	if align <= 1 {
		return value
	}
	return ((value + align - 1) / align) * align
}

// ---- constant expression evaluation (for field array sizes) ----

// ConstEval evaluates a compile-time constant integer expression. It supports
// literals; arithmetic, bitwise, comparison, and logical operators; integer casts;
// and sizeof of a scalar type. Anything else (a variable, a call, sizeof of an
// aggregate) is rejected. The mono pass reuses this for int-parameter value
// arguments.
func ConstEval(e *Expr) (int64, error) { return ConstEvalIn(e, nil) }

// ConstEvalIn is like ConstEval, but with optional layout context. With layouts
// supplied, sizeof(aggregate) folds to its computed size; without it, sizeof of a
// non-scalar still errors.
func ConstEvalIn(e *Expr, layouts *Layouts) (int64, error) {
	lerr := func(msg string) error { return &LayoutError{Message: msg, Pos: e.Span.Pos} }
	switch k := e.Kind.(type) {
	case *IntLit:
		return k.Value, nil
	case *CharLit:
		return k.Value, nil
	case *UnaryExpr:
		x, err := ConstEvalIn(k.Expr, layouts)
		if err != nil {
			return 0, err
		}
		switch k.Op {
		case UnOpNeg:
			return -x, nil
		case UnOpPos:
			return x, nil
		case UnOpNot:
			return b2i(x == 0), nil
		case UnOpBitNot:
			return ^x, nil
		default:
			return 0, lerr("array size must be a constant integer expression")
		}
	case *BinaryExpr:
		a, err := ConstEvalIn(k.Lhs, layouts)
		if err != nil {
			return 0, err
		}
		b, err := ConstEvalIn(k.Rhs, layouts)
		if err != nil {
			return 0, err
		}
		switch k.Op {
		case BinOpAdd:
			return a + b, nil
		case BinOpSub:
			return a - b, nil
		case BinOpMul:
			return a * b, nil
		case BinOpDiv:
			if b == 0 {
				return 0, lerr("division by zero in a constant expression")
			}
			return a / b, nil
		case BinOpMod:
			if b == 0 {
				return 0, lerr("division by zero in a constant expression")
			}
			return a % b, nil
		case BinOpBitAnd:
			return a & b, nil
		case BinOpBitOr:
			return a | b, nil
		case BinOpBitXor:
			return a ^ b, nil
		case BinOpShl:
			return a << uint32(b), nil
		case BinOpShr:
			return a >> uint32(b), nil
		case BinOpEq:
			return b2i(a == b), nil
		case BinOpNe:
			return b2i(a != b), nil
		case BinOpLt:
			return b2i(a < b), nil
		case BinOpGt:
			return b2i(a > b), nil
		case BinOpLe:
			return b2i(a <= b), nil
		case BinOpGe:
			return b2i(a >= b), nil
		case BinOpAnd:
			return b2i(a != 0 && b != 0), nil
		case BinOpOr:
			return b2i(a != 0 || b != 0), nil
		default:
			return 0, lerr("array size must be a constant integer expression")
		}
	case *CastExpr:
		// An integer cast is a no-op for constant folding.
		return ConstEvalIn(k.Expr, layouts)
	case *SizeofExpr:
		// sizeof(scalar) always folds; sizeof(aggregate) folds only with layout
		// context. sizeof(expr) needs type inference the layout pass doesn't run.
		if k.Type != nil {
			if s, ok := scalarSize(k.Type); ok {
				return int64(s), nil
			}
			if layouts != nil {
				return int64(layouts.SizeOf(k.Type)), nil
			}
			return 0, lerr("sizeof of a non-scalar type is not allowed here")
		}
		return 0, lerr("array size must be a constant integer expression")
	default:
		return 0, lerr("array size must be a constant integer expression")
	}
}
