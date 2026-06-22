package ast

// Runtime class reflection (HolyC's class metadata). For each named class — user
// classes and prelude classes alike — this pass synthesizes the descriptor tables
// that KClass.HC's CHashClass / CMemberLst describe, plus the body of Class(name):
//
//   - a `CMemberLst $reflm_<C>[n]` global holding one entry per member, and a
//     `CHashClass $refl_<C>` global heading the chain;
//   - top-level statements that fill them — member name (string), offset
//     (offset(C.m)), size (sizeof(member type)), type spelling (string), and the
//     `next` links — run at program entry before user code;
//   - `Class(name)` returning the matching descriptor (or NULL).
//
// It runs after parsing and before sema, so the synthesized AST is type-checked,
// laid out, and lowered like any other code — no new backend machinery is needed
// (descriptor globals are ordinary BSS filled by entry-time stores, and names are
// ordinary string literals). It is emitted only when the program actually uses
// Class/ClassRep, so reflection is pay-for-what-you-use.

import (
	"strconv"

	"github.com/adam-soph/solomon/hcc/source"
)

// SynthReflectMeta appends class-reflection descriptors and the Class() body to
// prog, in place. A no-op unless the user program calls Class or ClassRep.
func SynthReflectMeta(prog *Program) {
	if !usesReflection(prog) {
		return
	}

	// byName indexes every class definition (any file, including synthetic anonymous
	// aggregates), so member flattening can follow base classes and expand anonymous
	// embedded unions/structs.
	byName := map[string]*ClassDef{}
	for _, it := range prog.Items {
		if cd, ok := it.Kind.(*ClassDef); ok {
			byName[cd.Name] = cd
		}
	}

	var classes []*ClassDef
	seen := map[string]struct{}{}
	for _, it := range prog.Items {
		cd, ok := it.Kind.(*ClassDef)
		if !ok {
			continue
		}
		// Every named class is reflectable — user classes and prelude classes alike.
		// Skip only compiler-synthesized anonymous aggregates (their members are
		// promoted into their enclosing class) and any duplicate (a prototype plus
		// its definition both reach here).
		if isAnonField(cd.Name) {
			continue
		}
		if _, dup := seen[cd.Name]; dup {
			continue
		}
		seen[cd.Name] = struct{}{}
		classes = append(classes, cd)
	}

	var decls, inits []*Stmt
	for _, cd := range classes {
		hc := "$refl_" + cd.Name
		ml := "$reflm_" + cd.Name
		members := flattenMembers(cd, byName, map[string]struct{}{})
		n := len(members)

		if n > 0 {
			decls = append(decls, gvarDecl(ml, &ArrayType{Elem: &NamedType{Name: "CMemberLst"}, Size: gint(int64(n))}))
		}
		decls = append(decls, gvarDecl(hc, &NamedType{Name: "CHashClass"}))

		for i, f := range members {
			elem := func(field string) *Expr { return gmember(gindex(gident(ml), int64(i)), field) }
			inits = append(inits,
				gassign(elem("str"), gstr(f.name)),
				gassign(elem("off"), gexpr(&OffsetExpr{Class: cd.Name, Path: []string{f.name}})),
				gassign(elem("size"), gexpr(&SizeofExpr{Type: f.ty})),
				gassign(elem("member_class"), gstr(TypeString(f.ty))),
			)
			if i+1 < n {
				inits = append(inits, gassign(elem("next"), gaddr(gindex(gident(ml), int64(i+1)))))
			} else {
				inits = append(inits, gassign(elem("next"), gint(0)))
			}

			// Member metadata chain (format/data/...), when present.
			if k := len(f.meta); k > 0 {
				mm := "$reflmeta_" + cd.Name + "_" + strconv.Itoa(i)
				decls = append(decls, gvarDecl(mm, &ArrayType{Elem: &NamedType{Name: "CMemberMeta"}, Size: gint(int64(k))}))
				for j, md := range f.meta {
					me := func(field string) *Expr { return gmember(gindex(gident(mm), int64(j)), field) }
					inits = append(inits, gassign(me("key"), gstr(md.Key)))
					if md.IsStr {
						inits = append(inits, gassign(me("str"), gstr(md.Str)))
					} else {
						inits = append(inits, gassign(me("val"), gint(md.Int)))
					}
					if j+1 < k {
						inits = append(inits, gassign(me("next"), gaddr(gindex(gident(mm), int64(j+1)))))
					} else {
						inits = append(inits, gassign(me("next"), gint(0)))
					}
				}
				inits = append(inits, gassign(elem("meta"), gaddr(gindex(gident(mm), 0))))
			} else {
				inits = append(inits, gassign(elem("meta"), gint(0)))
			}
		}

		inits = append(inits,
			gassign(gmember(gident(hc), "str"), gstr(cd.Name)),
			gassign(gmember(gident(hc), "size"), gexpr(&SizeofExpr{Type: &NamedType{Name: cd.Name}})),
		)
		if n > 0 {
			inits = append(inits, gassign(gmember(gident(hc), "member_lst_and_root"), gaddr(gindex(gident(ml), 0))))
		} else {
			inits = append(inits, gassign(gmember(gident(hc), "member_lst_and_root"), gint(0)))
		}
	}

	// Descriptor globals and Class() are declarations (their order is irrelevant);
	// the init statements must run before user code, so the whole block is prepended
	// — it executes first in the synthesized @entry.
	synth := append(decls, classFunc(classes))
	synth = append(synth, inits...)
	prog.Items = append(synth, prog.Items...)
}

// usesReflection reports whether the user's own code (file 0) calls Class or
// ClassRep. The resident ClassRep always calls Class, so checking the whole
// program would always be true; restricting to file 0 keeps reflection
// pay-for-what-you-use.
func usesReflection(prog *Program) bool {
	names := []string{"Class", "ClassRep"}
	for _, it := range prog.Items {
		if it.Span.File == 0 && it.calls(names) {
			return true
		}
	}
	return false
}

// memberRef is one reflectable member after flattening: its name within the class,
// its type, and any metadata. Inherited and anonymous-union-promoted members are
// reached by their flat name, which offset()/sizeof() resolve against the class's
// flattened layout.
type memberRef struct {
	name string
	ty   Type
	meta []FieldMeta
}

// flattenMembers returns a class's reflectable members in layout order: first the
// base class's members (a base subobject sits at offset 0), then each own field —
// with anonymous embedded unions/structs expanded in place into the members they
// promote. seen guards against a malformed base cycle (the layout pass reports it).
func flattenMembers(cd *ClassDef, byName map[string]*ClassDef, seen map[string]struct{}) []memberRef {
	if _, ok := seen[cd.Name]; ok {
		return nil
	}
	seen[cd.Name] = struct{}{}

	var out []memberRef
	if cd.Base != "" {
		if b, ok := byName[cd.Base]; ok {
			out = append(out, flattenMembers(b, byName, seen)...)
		}
	}
	for _, f := range cd.Fields {
		if isAnonField(f.Name) {
			if nt, ok := f.Ty.(*NamedType); ok {
				if anon, ok := byName[nt.Name]; ok {
					out = append(out, flattenMembers(anon, byName, seen)...)
				}
			}
			continue
		}
		out = append(out, memberRef{name: f.Name, ty: f.Ty, meta: f.Meta})
	}
	return out
}

// classFunc builds `CHashClass *Class(U8 *name)`: one `if (_ReflStrEq(name, "C"))
// return &$refl_C;` per class, then `return NULL`.
func classFunc(classes []*ClassDef) *Stmt {
	var body Stmts
	for _, cd := range classes {
		cond := gexpr(&CallExpr{Callee: gident("_ReflStrEq"), Args: Exprs{gident("name"), gstr(cd.Name)}})
		ret := gstmt(&ReturnStmt{Value: gaddr(gident("$refl_" + cd.Name))})
		body = append(body, gstmt(&IfStmt{Cond: cond, Then: ret}))
	}
	body = append(body, gstmt(&ReturnStmt{Value: gint(0)}))
	return gstmt(&FuncDef{
		Ret:      &PtrType{Elem: &NamedType{Name: "CHashClass"}},
		Name:     "Class",
		Params:   []Param{{Ty: &PtrType{Elem: PrimTypeU8}, Name: "name", Span: gspan()}},
		Body:     body,
		IsPublic: true,
	})
}

// ---- synthetic-node constructors ----
//
// Every synthesized node carries GeneratedFile as its span's file id, so sema
// treats it as compiler-generated and exempt from file-privacy checks (it may
// reference any user class/member and the resident reflection helpers).

func gspan() source.Span { return source.Span{File: GeneratedFile} }

func gexpr(k ExprKind) *Expr { return NewExpr(k, gspan()) }
func gstmt(k StmtKind) *Stmt { return NewStmt(k, gspan()) }

func gint(v int64) *Expr    { return gexpr(&IntLit{Value: v}) }
func gstr(s string) *Expr   { return gexpr(&StrLit{Value: s}) }
func gident(n string) *Expr { return gexpr(&Ident{Name: n}) }

func gmember(base *Expr, field string) *Expr { return gexpr(&MemberExpr{Base: base, Field: field}) }
func gindex(base *Expr, i int64) *Expr       { return gexpr(&IndexExpr{Base: base, Index: gint(i)}) }
func gaddr(e *Expr) *Expr                    { return gexpr(&UnaryExpr{Op: UnOpAddrOf, Expr: e}) }

func gassign(target, value *Expr) *Stmt {
	return gstmt(&ExprStmt{Expr: gexpr(&AssignExpr{Op: AssignOpAssign, Target: target, Value: value})})
}

func gvarDecl(name string, ty Type) *Stmt {
	return gstmt(&VarDecl{Decls: []Declarator{{Name: name, Ty: ty, Span: gspan(), IsPublic: true}}})
}
