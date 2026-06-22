// Package server implements the HolyC language server: it owns the document store,
// runs the JSON-RPC message loop, and dispatches LSP requests and notifications to
// the analysis layer. Diagnostics are recomputed and published on every open/change;
// document symbols, hover, and completion are answered from the most recent good
// parse.
package server

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"

	"github.com/adam-soph/solomon/lsp/analysis"
	"github.com/adam-soph/solomon/lsp/jsonrpc"
	"github.com/adam-soph/solomon/lsp/protocol"
)

// serverName and serverVersion identify the server in the initialize handshake.
const (
	serverName    = "holyc-lsp"
	serverVersion = "0.1.0"
)

// document is one open file's state. text/version/mapper track the live revision;
// symbols/index hold the last clean parse so those features survive a transient
// edit error.
type document struct {
	uri     string
	path    string
	text    string
	version int
	mapper  *analysis.Mapper
	symbols []protocol.DocumentSymbol
	index   *analysis.Index
}

// Server is the language server. The message loop is single-threaded, so the
// document map needs no locking; only diagnostic writes can originate elsewhere and
// the connection serialises those.
type Server struct {
	conn     *jsonrpc.Conn
	log      *log.Logger
	triple   string
	docs     map[string]*document
	shutdown bool
}

// New builds a server over conn, logging to logger (which must write to stderr —
// stdout carries the protocol). targetOverride, if non-empty, fixes the target
// triple; otherwise the host's is used.
func New(conn *jsonrpc.Conn, logger *log.Logger, targetOverride string) *Server {
	return &Server{
		conn:   conn,
		log:    logger,
		triple: hostTriple(targetOverride),
		docs:   map[string]*document{},
	}
}

// Run reads and dispatches messages until the stream closes or the client sends
// exit. EOF is a clean shutdown.
func (s *Server) Run() error {
	for {
		msg, err := s.conn.Read()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		s.dispatch(msg)
	}
}

// dispatch routes one message. Requests (with an id) always get a response; unknown
// requests get MethodNotFound and unknown notifications are ignored.
func (s *Server) dispatch(msg *jsonrpc.Message) {
	switch msg.Method {
	case "initialize":
		s.handleInitialize(msg)
	case "initialized", "$/setTrace", "$/cancelRequest", "workspace/didChangeConfiguration":
		// No-op notifications.
	case "shutdown":
		s.shutdown = true
		s.conn.Respond(msg.ID, nil)
	case "exit":
		code := 1
		if s.shutdown {
			code = 0
		}
		os.Exit(code)
	case "textDocument/didOpen":
		s.handleDidOpen(msg)
	case "textDocument/didChange":
		s.handleDidChange(msg)
	case "textDocument/didClose":
		s.handleDidClose(msg)
	case "textDocument/didSave":
		// Text is already current from didChange; nothing to do.
	case "textDocument/documentSymbol":
		s.handleDocumentSymbol(msg)
	case "textDocument/hover":
		s.handleHover(msg)
	case "textDocument/completion":
		s.handleCompletion(msg)
	default:
		if !msg.IsNotification() {
			s.conn.RespondError(msg.ID, jsonrpc.CodeMethodNotFound, "unsupported method: "+msg.Method)
		}
	}
}

// ---- lifecycle ----

func (s *Server) handleInitialize(msg *jsonrpc.Message) {
	result := protocol.InitializeResult{
		Capabilities: protocol.ServerCapabilities{
			TextDocumentSync:       protocol.SyncFull,
			DocumentSymbolProvider: true,
			HoverProvider:          true,
			CompletionProvider:     &protocol.CompletionOptions{},
		},
		ServerInfo: &protocol.ServerInfo{Name: serverName, Version: serverVersion},
	}
	s.conn.Respond(msg.ID, result)
}

// ---- text synchronisation ----

func (s *Server) handleDidOpen(msg *jsonrpc.Message) {
	var p protocol.DidOpenTextDocumentParams
	if !s.decode(msg, &p) {
		return
	}
	doc := &document{
		uri:     p.TextDocument.URI,
		path:    uriToPath(p.TextDocument.URI),
		text:    p.TextDocument.Text,
		version: p.TextDocument.Version,
	}
	s.docs[doc.uri] = doc
	s.analyzeAndPublish(doc)
}

func (s *Server) handleDidChange(msg *jsonrpc.Message) {
	var p protocol.DidChangeTextDocumentParams
	if !s.decode(msg, &p) {
		return
	}
	doc := s.docs[p.TextDocument.URI]
	if doc == nil {
		return
	}
	// Full-sync: the last change event carries the complete document text.
	if n := len(p.ContentChanges); n > 0 {
		doc.text = p.ContentChanges[n-1].Text
	}
	doc.version = p.TextDocument.Version
	s.analyzeAndPublish(doc)
}

func (s *Server) handleDidClose(msg *jsonrpc.Message) {
	var p protocol.DidCloseTextDocumentParams
	if !s.decode(msg, &p) {
		return
	}
	delete(s.docs, p.TextDocument.URI)
	// Clear any diagnostics the editor is still showing for the closed file.
	s.conn.Notify("textDocument/publishDiagnostics", protocol.PublishDiagnosticsParams{
		URI:         p.TextDocument.URI,
		Diagnostics: []protocol.Diagnostic{},
	})
}

// analyzeAndPublish re-runs the front-end for doc, refreshes its mapper, updates
// the cached symbols/index on a clean parse, and publishes diagnostics.
func (s *Server) analyzeAndPublish(doc *document) {
	res := analysis.Analyze(doc.path, doc.text, s.triple)
	doc.mapper = analysis.NewMapper(doc.text)
	if res.OK {
		doc.symbols = res.Symbols
		doc.index = res.Index
	}
	diags := res.Diagnostics
	if diags == nil {
		diags = []protocol.Diagnostic{}
	}
	version := doc.version
	s.conn.Notify("textDocument/publishDiagnostics", protocol.PublishDiagnosticsParams{
		URI:         doc.uri,
		Version:     &version,
		Diagnostics: diags,
	})
}

// ---- feature requests ----

func (s *Server) handleDocumentSymbol(msg *jsonrpc.Message) {
	var p protocol.DocumentSymbolParams
	if !s.decode(msg, &p) {
		return
	}
	doc := s.docs[p.TextDocument.URI]
	symbols := []protocol.DocumentSymbol{}
	if doc != nil && doc.symbols != nil {
		symbols = doc.symbols
	}
	s.conn.Respond(msg.ID, symbols)
}

func (s *Server) handleHover(msg *jsonrpc.Message) {
	var p protocol.TextDocumentPositionParams
	if !s.decode(msg, &p) {
		return
	}
	doc := s.docs[p.TextDocument.URI]
	if doc == nil || doc.mapper == nil {
		s.conn.Respond(msg.ID, nil)
		return
	}
	off := doc.mapper.OffsetAt(p.Position)
	word := doc.mapper.WordAt(off)
	content, ok := analysis.HoverFor(word, doc.index)
	if !ok {
		s.conn.Respond(msg.ID, nil)
		return
	}
	start, end := doc.mapper.WordBounds(off)
	rng := protocol.Range{Start: doc.mapper.Position(start), End: doc.mapper.Position(end)}
	s.conn.Respond(msg.ID, protocol.Hover{Contents: content, Range: &rng})
}

func (s *Server) handleCompletion(msg *jsonrpc.Message) {
	var p protocol.CompletionParams
	if !s.decode(msg, &p) {
		return
	}
	doc := s.docs[p.TextDocument.URI]
	var index *analysis.Index
	if doc != nil {
		index = doc.index
	}
	s.conn.Respond(msg.ID, analysis.CompletionItems(index))
}

// decode unmarshals a request/notification's params into v. On failure it logs and,
// for a request, replies with InvalidParams; it returns whether decoding succeeded.
func (s *Server) decode(msg *jsonrpc.Message, v any) bool {
	if err := json.Unmarshal(msg.Params, v); err != nil {
		s.log.Printf("bad params for %s: %v", msg.Method, err)
		if !msg.IsNotification() {
			s.conn.RespondError(msg.ID, jsonrpc.CodeInvalidParams, err.Error())
		}
		return false
	}
	return true
}
