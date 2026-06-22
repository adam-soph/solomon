; Outline / symbol navigation.

(type_definition
  (class_specifier
    "class" @context
    name: (type_identifier) @name)) @item

(type_definition
  (union_specifier
    "union" @context
    name: (type_identifier) @name)) @item

(field_declaration
  type: (_) @context
  declarator: (_) @name) @item

; Function definitions (the return type may be wrapped in one or two pointers).
(function_definition
  (visibility_modifier)? @context
  type: (_) @context
  declarator: [
    (function_declarator
      declarator: (identifier) @name)
    (pointer_declarator
      declarator: (function_declarator
        declarator: (identifier) @name))
    (pointer_declarator
      declarator: (pointer_declarator
        declarator: (function_declarator
          declarator: (identifier) @name)))
  ]) @item

; Function prototypes (a declaration whose declarator is a function declarator).
(declaration
  (visibility_modifier)? @context
  type: (_) @context
  declarator: [
    (function_declarator
      declarator: (identifier) @name)
    (pointer_declarator
      declarator: (function_declarator
        declarator: (identifier) @name))
    (pointer_declarator
      declarator: (pointer_declarator
        declarator: (function_declarator
          declarator: (identifier) @name)))
  ]) @item

(preproc_define
  (preproc_keyword) @context
  name: (identifier) @name) @item

(comment) @annotation
