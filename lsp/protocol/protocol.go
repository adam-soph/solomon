// Package protocol holds the subset of Language Server Protocol types the HolyC
// server speaks. Only the fields the server reads or writes are modelled; the rest
// of each LSP message is ignored on decode and omitted on encode. Every type is a
// plain JSON-serialisable struct so the server can hand them straight to
// encoding/json.
//
// Positions follow the LSP convention: zero-based line, and a zero-based character
// offset counted in UTF-16 code units within that line (not bytes or runes). The
// analysis layer is responsible for converting the compiler's one-based,
// byte-oriented positions into this form.
package protocol

// Position is a zero-based (line, character) location. Character is a UTF-16 code
// unit offset within the line.
type Position struct {
	Line      uint32 `json:"line"`
	Character uint32 `json:"character"`
}

// Range is a half-open span [Start, End) of positions.
type Range struct {
	Start Position `json:"start"`
	End   Position `json:"end"`
}

// Location is a range within a specific document.
type Location struct {
	URI   string `json:"uri"`
	Range Range  `json:"range"`
}

// DiagnosticSeverity ranks a diagnostic. The server emits Error and Warning.
type DiagnosticSeverity int

const (
	SeverityError       DiagnosticSeverity = 1
	SeverityWarning     DiagnosticSeverity = 2
	SeverityInformation DiagnosticSeverity = 3
	SeverityHint        DiagnosticSeverity = 4
)

// Diagnostic is a single problem reported against a document.
type Diagnostic struct {
	Range    Range              `json:"range"`
	Severity DiagnosticSeverity `json:"severity,omitempty"`
	Source   string             `json:"source,omitempty"`
	Message  string             `json:"message"`
}

// ---- text document synchronisation ----

// TextDocumentIdentifier names a document by URI.
type TextDocumentIdentifier struct {
	URI string `json:"uri"`
}

// VersionedTextDocumentIdentifier names a document and the revision it refers to.
type VersionedTextDocumentIdentifier struct {
	URI     string `json:"uri"`
	Version int    `json:"version"`
}

// TextDocumentItem is a newly opened document with its full text.
type TextDocumentItem struct {
	URI        string `json:"uri"`
	LanguageID string `json:"languageId"`
	Version    int    `json:"version"`
	Text       string `json:"text"`
}

// TextDocumentPositionParams is the common shape of position-based requests
// (hover, completion, definition).
type TextDocumentPositionParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
	Position     Position               `json:"position"`
}

// DidOpenTextDocumentParams is the body of textDocument/didOpen.
type DidOpenTextDocumentParams struct {
	TextDocument TextDocumentItem `json:"textDocument"`
}

// TextDocumentContentChangeEvent is one edit. With full-document sync (the mode
// this server advertises) Range is absent and Text is the whole new document.
type TextDocumentContentChangeEvent struct {
	Range *Range `json:"range,omitempty"`
	Text  string `json:"text"`
}

// DidChangeTextDocumentParams is the body of textDocument/didChange.
type DidChangeTextDocumentParams struct {
	TextDocument   VersionedTextDocumentIdentifier  `json:"textDocument"`
	ContentChanges []TextDocumentContentChangeEvent `json:"contentChanges"`
}

// DidCloseTextDocumentParams is the body of textDocument/didClose.
type DidCloseTextDocumentParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
}

// DidSaveTextDocumentParams is the body of textDocument/didSave.
type DidSaveTextDocumentParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
	Text         string                 `json:"text,omitempty"`
}

// PublishDiagnosticsParams is the body of the server->client
// textDocument/publishDiagnostics notification.
type PublishDiagnosticsParams struct {
	URI         string       `json:"uri"`
	Version     *int         `json:"version,omitempty"`
	Diagnostics []Diagnostic `json:"diagnostics"`
}

// ---- lifecycle ----

// InitializeParams is the body of the initialize request. Only the fields the
// server consults are modelled.
type InitializeParams struct {
	ProcessID *int   `json:"processId"`
	RootURI   string `json:"rootUri"`
	RootPath  string `json:"rootPath"`
}

// InitializeResult is the response to initialize.
type InitializeResult struct {
	Capabilities ServerCapabilities `json:"capabilities"`
	ServerInfo   *ServerInfo        `json:"serverInfo,omitempty"`
}

// ServerInfo identifies the server to the client.
type ServerInfo struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
}

// TextDocumentSyncKind selects how the client streams edits. Full means every
// change carries the entire document text.
type TextDocumentSyncKind int

const (
	SyncNone        TextDocumentSyncKind = 0
	SyncFull        TextDocumentSyncKind = 1
	SyncIncremental TextDocumentSyncKind = 2
)

// ServerCapabilities advertises which requests the server answers.
type ServerCapabilities struct {
	TextDocumentSync       TextDocumentSyncKind `json:"textDocumentSync"`
	DocumentSymbolProvider bool                 `json:"documentSymbolProvider"`
	HoverProvider          bool                 `json:"hoverProvider"`
	CompletionProvider     *CompletionOptions   `json:"completionProvider,omitempty"`
}

// CompletionOptions configures completion. TriggerCharacters re-invokes
// completion when one is typed.
type CompletionOptions struct {
	TriggerCharacters []string `json:"triggerCharacters,omitempty"`
}

// ---- document symbols ----

// DocumentSymbolParams is the body of textDocument/documentSymbol.
type DocumentSymbolParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
}

// SymbolKind classifies a symbol for the editor's outline/icons.
type SymbolKind int

const (
	SymbolKindFile     SymbolKind = 1
	SymbolKindClass    SymbolKind = 5
	SymbolKindField    SymbolKind = 8
	SymbolKindFunction SymbolKind = 12
	SymbolKindVariable SymbolKind = 13
	SymbolKindStruct   SymbolKind = 23
)

// DocumentSymbol is one entry in a document's outline. Range covers the whole
// definition; SelectionRange should cover just the name. Children nests fields
// under their class.
type DocumentSymbol struct {
	Name           string           `json:"name"`
	Detail         string           `json:"detail,omitempty"`
	Kind           SymbolKind       `json:"kind"`
	Range          Range            `json:"range"`
	SelectionRange Range            `json:"selectionRange"`
	Children       []DocumentSymbol `json:"children,omitempty"`
}

// ---- hover ----

// MarkupKind is the format of a MarkupContent value ("plaintext" or "markdown").
type MarkupKind string

const (
	PlainText MarkupKind = "plaintext"
	Markdown  MarkupKind = "markdown"
)

// MarkupContent is formatted text shown to the user.
type MarkupContent struct {
	Kind  MarkupKind `json:"kind"`
	Value string     `json:"value"`
}

// Hover is the response to textDocument/hover.
type Hover struct {
	Contents MarkupContent `json:"contents"`
	Range    *Range        `json:"range,omitempty"`
}

// ---- completion ----

// CompletionParams is the body of textDocument/completion.
type CompletionParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
	Position     Position               `json:"position"`
}

// CompletionItemKind classifies a completion entry for the editor's icons.
type CompletionItemKind int

const (
	CompletionKindFunction  CompletionItemKind = 3
	CompletionKindVariable  CompletionItemKind = 6
	CompletionKindClass     CompletionItemKind = 7
	CompletionKindKeyword   CompletionItemKind = 14
	CompletionKindStruct    CompletionItemKind = 22
	CompletionKindTypeParam CompletionItemKind = 25
)

// CompletionItem is one suggestion.
type CompletionItem struct {
	Label         string             `json:"label"`
	Kind          CompletionItemKind `json:"kind,omitempty"`
	Detail        string             `json:"detail,omitempty"`
	Documentation string             `json:"documentation,omitempty"`
	InsertText    string             `json:"insertText,omitempty"`
}
