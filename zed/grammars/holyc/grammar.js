/// <reference types="tree-sitter-cli/dsl" />
// @ts-check

// tree-sitter grammar for HolyC, as accepted by the solomon/hcc compiler.
//
// HolyC is C-shaped, so the skeleton (declarators, the expression precedence
// ladder, statements) follows tree-sitter-c. The dialect-specific pieces are:
//   * a fixed set of primitive types: U0 I0 I8 U8 I16 U16 I32 U32 I64 U64 F64
//     (no `int`/`char`/`float`; the default integer is I64, there is no F32),
//   * `class` / `union` aggregates and the `public` visibility modifier in place
//     of C's `struct` / `typedef` / storage classes,
//   * `try` / `catch` / `throw`, `lock`, `goto`, `sub_switch`, and switch ranges,
//   * multi-character char constants ('AB' packs little-endian into an I64),
//   * `#include "..."` / `#define` and friends (paths use the TempleOS `::` prefix
//     inside the quotes, so they need no special lexing).
//
// The goal is faithful highlighting/outline/indent for real HolyC, so the grammar
// errs toward parsing the prelude and ordinary user code without ERROR nodes
// rather than toward rejecting every ill-typed program.

const PREC = {
  // Lowest to highest. Mirrors C; HolyC's exact operator precedence differs in
  // spots but that only matters for evaluation, not for tokenising/highlighting.
  COMMA: -2,
  ASSIGN: -1,
  CONDITIONAL: 1,
  LOGICAL_OR: 2,
  LOGICAL_AND: 3,
  LOGICAL_XOR: 4, // ^^ (logical XOR — a HolyC operator)
  BIT_OR: 5,
  BIT_XOR: 6,
  BIT_AND: 7,
  EQUALITY: 8,
  RELATIONAL: 9,
  SHIFT: 11,
  ADD: 12,
  MULTIPLY: 13,
  CAST: 14,
  SIZEOF: 15,
  UNARY: 16,
  POSTFIX: 17,
  CALL: 18,
  FIELD: 19,
};

const PRIMITIVE_TYPES = [
  'U0', 'I0', 'I8', 'U8', 'I16', 'U16', 'I32', 'U32', 'I64', 'U64', 'F64',
];

module.exports = grammar({
  name: 'holyc',

  word: $ => $.identifier,

  extras: $ => [
    /\s|\\\r?\n/,
    $.comment,
  ],

  inline: $ => [
    $._top_level_item,
    $._block_item,
    $._statement,
    $._type_identifier,
    $._field_identifier,
    $._statement_identifier,
  ],

  conflicts: $ => [
    [$._type_specifier, $._expression],
    [$._declarator, $._type_specifier],
  ],

  rules: {
    source_file: $ => repeat($._top_level_item),

    _top_level_item: $ => choice(
      $.preproc_include,
      $.preproc_define,
      $.preproc_directive,
      $.type_definition,
      $.function_definition,
      $.declaration,
      $._statement,
    ),

    // ------------------------------------------------------------------
    // Preprocessor
    //
    // Directives are line-oriented. Only #include and #define carry structure
    // worth highlighting in detail; everything else (#undef / #if* / #else /
    // #endif / #exe / ...) is captured generically as a directive plus the rest
    // of its line, which is enough to colour it without modelling conditional
    // nesting (the prelude uses none).
    // ------------------------------------------------------------------
    preproc_include: $ => seq(
      alias($._include_directive, $.preproc_keyword),
      field('path', $.string_literal),
    ),

    preproc_define: $ => seq(
      alias($._define_directive, $.preproc_keyword),
      field('name', $.identifier),
      optional(field('value', $.preproc_arg)),
    ),

    preproc_directive: $ => seq(
      alias($._generic_directive, $.preproc_keyword),
      optional(field('argument', $.preproc_arg)),
    ),

    _include_directive: _ => token(prec(1, seq('#', /[ \t]*/, 'include'))),
    _define_directive: _ => token(prec(1, seq('#', /[ \t]*/, 'define'))),
    _generic_directive: _ => token(seq('#', /[ \t]*/, /[a-zA-Z_]\w*/)),

    // The remainder of a directive line, as one opaque token. High lexer
    // precedence so it wins over re-lexing the line as ordinary code; it is only
    // ever a valid token immediately after a directive, so it cannot leak.
    preproc_arg: _ => token(prec(2, /[^\n]+/)),

    // ------------------------------------------------------------------
    // Declarations & functions
    // ------------------------------------------------------------------
    function_definition: $ => seq(
      optional($.visibility_modifier),
      field('type', $._type_specifier),
      field('declarator', $._declarator),
      field('body', $.compound_statement),
    ),

    // `A *b = c;` is ambiguous with the expression `A * b = c` (multiply then
    // assign), since a user type name is also a valid identifier. The positive
    // dynamic precedence makes the declaration win whenever both parse.
    declaration: $ => prec.dynamic(1, seq(
      optional($.visibility_modifier),
      field('type', $._type_specifier),
      commaSep(field('declarator', choice($._declarator, $.init_declarator))),
      ';',
    )),

    visibility_modifier: _ => 'public',

    // `class Foo {...}` / `union Foo {...}` — a HolyC aggregate definition. The
    // trailing `;` is optional (TempleOS HolyC, unlike C).
    type_definition: $ => prec.right(seq(
      optional($.visibility_modifier),
      choice($.class_specifier, $.union_specifier),
      optional(';'),
    )),

    init_declarator: $ => seq(
      field('declarator', $._declarator),
      '=',
      field('value', choice($._expression, $.initializer_list)),
    ),

    // ---- declarators -------------------------------------------------
    _declarator: $ => choice(
      $.pointer_declarator,
      $.function_declarator,
      $.array_declarator,
      $.parenthesized_declarator,
      $.identifier,
    ),

    parenthesized_declarator: $ => seq('(', $._declarator, ')'),

    pointer_declarator: $ => prec.right(seq('*', field('declarator', $._declarator))),

    function_declarator: $ => prec.right(1, seq(
      field('declarator', $._declarator),
      field('parameters', $.parameter_list),
    )),

    array_declarator: $ => prec.right(1, seq(
      field('declarator', $._declarator),
      '[',
      optional(field('size', $._expression)),
      ']',
    )),

    // ---- abstract declarators (casts, unnamed params) ----------------
    _abstract_declarator: $ => choice(
      $.abstract_pointer_declarator,
      $.abstract_function_declarator,
      $.abstract_array_declarator,
      $.abstract_parenthesized_declarator,
    ),

    abstract_parenthesized_declarator: $ => seq('(', $._abstract_declarator, ')'),

    abstract_pointer_declarator: $ => prec.right(seq('*', optional($._abstract_declarator))),

    abstract_function_declarator: $ => prec.right(1, seq(
      optional($._abstract_declarator),
      field('parameters', $.parameter_list),
    )),

    abstract_array_declarator: $ => prec.right(1, seq(
      optional($._abstract_declarator),
      '[',
      optional($._expression),
      ']',
    )),

    // ---- parameters --------------------------------------------------
    parameter_list: $ => seq(
      '(',
      commaSep(choice($.parameter_declaration, $.variadic_parameter)),
      ')',
    ),

    parameter_declaration: $ => seq(
      field('type', $._type_specifier),
      optional(field('declarator', choice($._declarator, $._abstract_declarator))),
      optional(seq('=', field('default', $._expression))),
    ),

    variadic_parameter: _ => '...',

    // ------------------------------------------------------------------
    // Types
    // ------------------------------------------------------------------
    _type_specifier: $ => choice(
      $.primitive_type,
      $._type_identifier,
    ),

    primitive_type: _ => token(choice(...PRIMITIVE_TYPES)),

    // A bare identifier used where a type is expected names a user class (or a
    // `#define`d type name).
    _type_identifier: $ => alias($.identifier, $.type_identifier),

    type_descriptor: $ => seq(
      field('type', $._type_specifier),
      optional(field('declarator', $._abstract_declarator)),
    ),

    class_specifier: $ => prec.right(seq(
      'class',
      choice(
        seq(field('name', $._type_identifier), optional($.field_declaration_list)),
        $.field_declaration_list,
      ),
    )),

    union_specifier: $ => prec.right(seq(
      'union',
      choice(
        seq(field('name', $._type_identifier), optional($.field_declaration_list)),
        $.field_declaration_list,
      ),
    )),

    field_declaration_list: $ => seq('{', repeat($.field_declaration), '}'),

    field_declaration: $ => seq(
      field('type', $._type_specifier),
      commaSep(field('declarator', $._declarator)),
      ';',
    ),

    // ------------------------------------------------------------------
    // Statements
    // ------------------------------------------------------------------
    _statement: $ => choice(
      $.compound_statement,
      $.expression_statement,
      $.if_statement,
      $.while_statement,
      $.do_statement,
      $.for_statement,
      $.switch_statement,
      $.sub_switch_statement,
      $.return_statement,
      $.break_statement,
      $.goto_statement,
      $.labeled_statement,
      $.case_statement,
      $.try_statement,
      $.throw_statement,
      $.lock_statement,
    ),

    _block_item: $ => choice(
      $.type_definition,
      $.declaration,
      $._statement,
      $.preproc_include,
      $.preproc_define,
      $.preproc_directive,
    ),

    compound_statement: $ => seq('{', repeat($._block_item), '}'),

    expression_statement: $ => seq(
      optional(choice($._expression, $.comma_expression)),
      ';',
    ),

    if_statement: $ => prec.right(seq(
      'if',
      field('condition', $.parenthesized_expression),
      field('consequence', $._statement),
      optional(seq('else', field('alternative', $._statement))),
    )),

    while_statement: $ => seq(
      'while',
      field('condition', $.parenthesized_expression),
      field('body', $._statement),
    ),

    do_statement: $ => seq(
      'do',
      field('body', $._statement),
      'while',
      field('condition', $.parenthesized_expression),
      ';',
    ),

    for_statement: $ => seq(
      'for',
      '(',
      field('initializer', optional(choice($.declaration, seq(optional(choice($._expression, $.comma_expression)), ';')))),
      field('condition', optional(choice($._expression, $.comma_expression))),
      ';',
      field('update', optional(choice($._expression, $.comma_expression))),
      ')',
      field('body', $._statement),
    ),

    // HolyC accepts both `switch (e) {}` and the jump-table form `switch [e] {}`.
    switch_statement: $ => seq(
      'switch',
      field('condition', choice($.parenthesized_expression, $.bracketed_expression)),
      field('body', $.compound_statement),
    ),

    sub_switch_statement: $ => seq(
      'sub_switch',
      field('condition', choice($.parenthesized_expression, $.bracketed_expression)),
      field('body', $.compound_statement),
    ),

    bracketed_expression: $ => seq('[', $._expression, ']'),

    case_statement: $ => prec.right(seq(
      choice(
        seq('case', optional(field('value', $._expression)),
          optional(seq('...', field('end', $._expression)))),
        'default',
        'start',
        'end',
      ),
      ':',
      repeat($._block_item),
    )),

    return_statement: $ => seq('return', optional(choice($._expression, $.comma_expression)), ';'),

    break_statement: _ => seq('break', ';'),

    goto_statement: $ => seq('goto', field('label', $._statement_identifier), ';'),

    labeled_statement: $ => seq(
      field('label', $._statement_identifier),
      ':',
      $._statement,
    ),

    try_statement: $ => seq(
      'try',
      field('body', $.compound_statement),
      'catch',
      field('handler', $.compound_statement),
    ),

    throw_statement: $ => seq('throw', optional($._expression), ';'),

    lock_statement: $ => seq('lock', field('body', $._statement)),

    _statement_identifier: $ => alias($.identifier, $.statement_identifier),

    // ------------------------------------------------------------------
    // Expressions
    // ------------------------------------------------------------------
    _expression: $ => choice(
      $.identifier,
      $.number_literal,
      $.string_literal,
      $.char_literal,
      $.true,
      $.false,
      $.null,
      $.parenthesized_expression,
      $.unary_expression,
      $.binary_expression,
      $.assignment_expression,
      $.update_expression,
      $.conditional_expression,
      $.cast_expression,
      $.sizeof_expression,
      $.offset_expression,
      $.call_expression,
      $.subscript_expression,
      $.field_expression,
      $.pointer_expression,
    ),

    parenthesized_expression: $ => seq('(', choice($._expression, $.comma_expression), ')'),

    comma_expression: $ => seq(
      field('left', $._expression),
      ',',
      field('right', choice($._expression, $.comma_expression)),
    ),

    initializer_list: $ => seq(
      '{',
      commaSep(choice($._expression, $.initializer_list)),
      optional(','),
      '}',
    ),

    unary_expression: $ => prec.left(PREC.UNARY, seq(
      field('operator', choice('!', '~', '-', '+')),
      field('argument', $._expression),
    )),

    // `&x` (address-of) and `*p` (dereference).
    pointer_expression: $ => prec.left(PREC.UNARY, seq(
      field('operator', choice('*', '&')),
      field('argument', $._expression),
    )),

    update_expression: $ => {
      const argument = field('argument', $._expression);
      const operator = field('operator', choice('--', '++'));
      return prec.right(PREC.UNARY, choice(
        seq(operator, argument),
        seq(argument, operator),
      ));
    },

    binary_expression: $ => {
      const table = [
        ['+', PREC.ADD],
        ['-', PREC.ADD],
        ['*', PREC.MULTIPLY],
        ['/', PREC.MULTIPLY],
        ['%', PREC.MULTIPLY],
        ['||', PREC.LOGICAL_OR],
        ['&&', PREC.LOGICAL_AND],
        ['^^', PREC.LOGICAL_XOR],
        ['|', PREC.BIT_OR],
        ['^', PREC.BIT_XOR],
        ['&', PREC.BIT_AND],
        ['==', PREC.EQUALITY],
        ['!=', PREC.EQUALITY],
        ['>', PREC.RELATIONAL],
        ['>=', PREC.RELATIONAL],
        ['<=', PREC.RELATIONAL],
        ['<', PREC.RELATIONAL],
        ['<<', PREC.SHIFT],
        ['>>', PREC.SHIFT],
      ];
      return choice(...table.map(([operator, precedence]) =>
        prec.left(precedence, seq(
          field('left', $._expression),
          field('operator', operator),
          field('right', $._expression),
        )),
      ));
    },

    assignment_expression: $ => prec.right(PREC.ASSIGN, seq(
      field('left', $._expression),
      field('operator', choice(
        '=', '+=', '-=', '*=', '/=', '%=',
        '&=', '|=', '^=', '<<=', '>>=',
      )),
      field('right', choice($._expression, $.initializer_list)),
    )),

    conditional_expression: $ => prec.right(PREC.CONDITIONAL, seq(
      field('condition', $._expression),
      '?',
      field('consequence', $._expression),
      ':',
      field('alternative', $._expression),
    )),

    cast_expression: $ => prec(PREC.CAST, seq(
      '(',
      field('type', $.type_descriptor),
      ')',
      field('value', $._expression),
    )),

    sizeof_expression: $ => prec(PREC.SIZEOF, seq(
      'sizeof',
      choice(
        field('value', $._expression),
        seq('(', field('type', $.type_descriptor), ')'),
      ),
    )),

    // `offset(Class.member)` — a HolyC built-in.
    offset_expression: $ => prec(PREC.SIZEOF, seq(
      'offset',
      '(',
      field('value', $._expression),
      ')',
    )),

    call_expression: $ => prec(PREC.CALL, seq(
      field('function', $._expression),
      field('arguments', $.argument_list),
    )),

    argument_list: $ => seq('(', commaSep($._expression), ')'),

    subscript_expression: $ => prec(PREC.FIELD, seq(
      field('argument', $._expression),
      '[',
      field('index', $._expression),
      ']',
    )),

    field_expression: $ => prec(PREC.FIELD, seq(
      field('argument', $._expression),
      field('operator', choice('.', '->')),
      field('field', $._field_identifier),
    )),

    _field_identifier: $ => alias($.identifier, $.field_identifier),

    // ------------------------------------------------------------------
    // Literals & terminals
    // ------------------------------------------------------------------
    identifier: _ => /[a-zA-Z_]\w*/,

    number_literal: _ => {
      const hex = /0[xX][0-9a-fA-F]+/;
      const dec = /\d+/;
      const float = /(\d+\.\d+([eE][+-]?\d+)?|\d+[eE][+-]?\d+|\.\d+([eE][+-]?\d+)?)/;
      return token(choice(hex, float, dec));
    },

    string_literal: $ => seq(
      '"',
      repeat(choice(
        $.escape_sequence,
        token.immediate(prec(1, /[^"\\\n]+/)),
      )),
      '"',
    ),

    // HolyC char constants may pack up to 8 bytes ('AB' == 0x4241).
    char_literal: $ => seq(
      '\'',
      repeat1(choice(
        $.escape_sequence,
        token.immediate(/[^'\\\n]/),
      )),
      '\'',
    ),

    escape_sequence: _ => token.immediate(seq(
      '\\',
      choice(
        /[abfnrtv'"`\\0]/,
        /x[0-9a-fA-F]{1,2}/,
      ),
    )),

    true: _ => 'TRUE',
    false: _ => 'FALSE',
    null: _ => 'NULL',

    comment: _ => token(choice(
      seq('//', /[^\n]*/),
      seq('/*', /[^*]*\*+([^/*][^*]*\*+)*/, '/'),
    )),
  },
});

/**
 * Zero-or-more comma-separated `rule`s, no trailing comma.
 * @param {RuleOrLiteral} rule
 */
function commaSep(rule) {
  return optional(commaSep1(rule));
}

/**
 * One-or-more comma-separated `rule`s, no trailing comma.
 * @param {RuleOrLiteral} rule
 */
function commaSep1(rule) {
  return seq(rule, repeat(seq(',', rule)));
}
