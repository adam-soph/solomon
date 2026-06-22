; HolyC syntax highlighting.
; Zed applies the last matching pattern for a node, so generic captures come
; first and more specific ones override them further down.

; ---- keywords ----
[
  "class"
  "union"
  "sizeof"
  "offset"
] @keyword

(visibility_modifier) @keyword

[
  "if"
  "else"
  "while"
  "do"
  "for"
  "switch"
  "sub_switch"
  "case"
  "default"
  "start"
  "end"
  "break"
  "return"
  "goto"
  "try"
  "catch"
  "throw"
  "lock"
] @keyword.control

(preproc_keyword) @keyword.preproc @preproc

; ---- operators ----
[
  "="
  "+="
  "-="
  "*="
  "/="
  "%="
  "&="
  "|="
  "^="
  "<<="
  ">>="
  "++"
  "--"
  "+"
  "-"
  "*"
  "/"
  "%"
  "~"
  "&"
  "|"
  "^"
  "<<"
  ">>"
  "!"
  "&&"
  "||"
  "^^"
  "=="
  "!="
  "<"
  ">"
  "<="
  ">="
  "->"
  "?"
  ":"
] @operator

[
  "."
  ";"
  ","
] @punctuation.delimiter

(variadic_parameter) @punctuation.special

[
  "{"
  "}"
  "("
  ")"
  "["
  "]"
] @punctuation.bracket

; ---- literals ----
[
  (string_literal)
  (char_literal)
] @string

(escape_sequence) @string.escape

(number_literal) @number

[
  (true)
  (false)
] @boolean

(null) @constant.builtin

(comment) @comment

; ---- names ----
(identifier) @variable

; ALL_CAPS identifiers read as constants (e.g. #define names, TRUE/FALSE/NULL uses).
((identifier) @constant
  (#match? @constant "^_*[A-Z][A-Z\\d_]*$"))

(call_expression
  function: (identifier) @function)

(call_expression
  function: (field_expression
    field: (field_identifier) @function))

(function_declarator
  declarator: (identifier) @function)

(field_identifier) @property

(statement_identifier) @label

[
  (type_identifier)
  (primitive_type)
] @type
