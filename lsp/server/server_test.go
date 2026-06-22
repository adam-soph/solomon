package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"testing"

	"github.com/adam-soph/solomon/lsp/jsonrpc"
	"github.com/adam-soph/solomon/lsp/protocol"
)

// frame renders v as a Content-Length-framed JSON-RPC message, the wire format the
// server reads.
func frame(t *testing.T, v any) []byte {
	t.Helper()
	body, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return []byte(fmt.Sprintf("Content-Length: %d\r\n\r\n%s", len(body), body))
}

// drive feeds the framed messages to a fresh server, runs it to EOF, and returns
// every framed message the server wrote back.
func drive(t *testing.T, msgs ...any) []*jsonrpc.Message {
	t.Helper()
	var in bytes.Buffer
	for _, m := range msgs {
		in.Write(frame(t, m))
	}
	var out bytes.Buffer
	srv := New(jsonrpc.NewConn(&in, &out), log.New(io.Discard, "", 0), "")
	if err := srv.Run(); err != nil {
		t.Fatalf("server run: %v", err)
	}

	reader := jsonrpc.NewConn(bytes.NewReader(out.Bytes()), io.Discard)
	var got []*jsonrpc.Message
	for {
		m, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("parse server output: %v", err)
		}
		got = append(got, m)
	}
	return got
}

// responseTo returns the response message with the given numeric id.
func responseTo(t *testing.T, msgs []*jsonrpc.Message, id int) *jsonrpc.Message {
	t.Helper()
	for _, m := range msgs {
		if len(m.ID) == 0 {
			continue
		}
		var got int
		if json.Unmarshal(m.ID, &got) == nil && got == id {
			return m
		}
	}
	t.Fatalf("no response for id %d", id)
	return nil
}

// lastDiagnostics returns the diagnostics from the final publishDiagnostics
// notification for uri.
func lastDiagnostics(t *testing.T, msgs []*jsonrpc.Message, uri string) []protocol.Diagnostic {
	t.Helper()
	var found *protocol.PublishDiagnosticsParams
	for _, m := range msgs {
		if m.Method != "textDocument/publishDiagnostics" {
			continue
		}
		var p protocol.PublishDiagnosticsParams
		if json.Unmarshal(m.Params, &p) != nil || p.URI != uri {
			continue
		}
		cp := p
		found = &cp
	}
	if found == nil {
		t.Fatalf("no publishDiagnostics for %s", uri)
	}
	return found.Diagnostics
}

const goodProgram = `
I64 Sum(I64 n)
{
  I64 i, s = 0;
  for (i = 1; i <= n; i++)
    s += i;
  return s;
}
Print("%d\n", Sum(10));
`

func openParams(uri, text string) map[string]any {
	return map[string]any{
		"textDocument": map[string]any{
			"uri": uri, "languageId": "holyc", "version": 1, "text": text,
		},
	}
}

func TestInitializeAdvertisesCapabilities(t *testing.T) {
	msgs := drive(t,
		map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{}},
	)
	resp := responseTo(t, msgs, 1)
	var res protocol.InitializeResult
	if err := json.Unmarshal(resp.Result, &res); err != nil {
		t.Fatalf("decode initialize result: %v", err)
	}
	if res.Capabilities.TextDocumentSync != protocol.SyncFull {
		t.Errorf("TextDocumentSync = %d, want Full", res.Capabilities.TextDocumentSync)
	}
	if !res.Capabilities.DocumentSymbolProvider || !res.Capabilities.HoverProvider {
		t.Errorf("missing symbol/hover capability: %+v", res.Capabilities)
	}
	if res.Capabilities.CompletionProvider == nil {
		t.Errorf("missing completion capability")
	}
}

func TestCleanProgramHasNoDiagnostics(t *testing.T) {
	uri := "file:///tmp/sum.HC"
	msgs := drive(t,
		map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{}},
		map[string]any{"jsonrpc": "2.0", "method": "textDocument/didOpen", "params": openParams(uri, goodProgram)},
	)
	if diags := lastDiagnostics(t, msgs, uri); len(diags) != 0 {
		t.Errorf("clean program produced %d diagnostics: %+v", len(diags), diags)
	}
}

func TestSemanticErrorProducesDiagnostic(t *testing.T) {
	uri := "file:///tmp/bad.HC"
	bad := "I64 F()\n{\n  return undefined_var;\n}\n"
	msgs := drive(t,
		map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{}},
		map[string]any{"jsonrpc": "2.0", "method": "textDocument/didOpen", "params": openParams(uri, bad)},
	)
	diags := lastDiagnostics(t, msgs, uri)
	if len(diags) == 0 {
		t.Fatalf("expected a diagnostic for an undefined identifier")
	}
	// The error points at `undefined_var` on line index 2 (0-based).
	if diags[0].Range.Start.Line != 2 {
		t.Errorf("diagnostic on line %d, want 2: %+v", diags[0].Range.Start.Line, diags[0])
	}
	if diags[0].Severity != protocol.SeverityError {
		t.Errorf("severity = %d, want Error", diags[0].Severity)
	}
}

func TestDocumentSymbolListsDefinitions(t *testing.T) {
	uri := "file:///tmp/sum.HC"
	msgs := drive(t,
		map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{}},
		map[string]any{"jsonrpc": "2.0", "method": "textDocument/didOpen", "params": openParams(uri, goodProgram)},
		map[string]any{"jsonrpc": "2.0", "id": 2, "method": "textDocument/documentSymbol",
			"params": map[string]any{"textDocument": map[string]any{"uri": uri}}},
	)
	var syms []protocol.DocumentSymbol
	if err := json.Unmarshal(responseTo(t, msgs, 2).Result, &syms); err != nil {
		t.Fatalf("decode symbols: %v", err)
	}
	var names []string
	for _, s := range syms {
		names = append(names, s.Name)
	}
	if !contains(names, "Sum") {
		t.Errorf("document symbols %v missing user function Sum", names)
	}
	// Only the user's file (File 0) — never the hundreds of prelude symbols.
	if len(syms) > 4 {
		t.Errorf("expected only the user's top-level symbols, got %d: %v", len(syms), names)
	}
}

func TestHoverOnBuiltinType(t *testing.T) {
	uri := "file:///tmp/sum.HC"
	msgs := drive(t,
		map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{}},
		map[string]any{"jsonrpc": "2.0", "method": "textDocument/didOpen", "params": openParams(uri, goodProgram)},
		// Line 1 ("I64 Sum(...)"), char 0 sits on the I64 keyword.
		map[string]any{"jsonrpc": "2.0", "id": 2, "method": "textDocument/hover",
			"params": map[string]any{"textDocument": map[string]any{"uri": uri},
				"position": map[string]any{"line": 1, "character": 0}}},
	)
	var hover protocol.Hover
	if err := json.Unmarshal(responseTo(t, msgs, 2).Result, &hover); err != nil {
		t.Fatalf("decode hover: %v", err)
	}
	if !bytes.Contains([]byte(hover.Contents.Value), []byte("I64")) {
		t.Errorf("hover did not describe I64: %q", hover.Contents.Value)
	}
}

func TestCompletionIncludesKeywordsAndStdlib(t *testing.T) {
	uri := "file:///tmp/sum.HC"
	msgs := drive(t,
		map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{}},
		map[string]any{"jsonrpc": "2.0", "method": "textDocument/didOpen", "params": openParams(uri, goodProgram)},
		map[string]any{"jsonrpc": "2.0", "id": 2, "method": "textDocument/completion",
			"params": map[string]any{"textDocument": map[string]any{"uri": uri},
				"position": map[string]any{"line": 9, "character": 0}}},
	)
	var items []protocol.CompletionItem
	if err := json.Unmarshal(responseTo(t, msgs, 2).Result, &items); err != nil {
		t.Fatalf("decode completion: %v", err)
	}
	var labels []string
	for _, it := range items {
		labels = append(labels, it.Label)
	}
	for _, want := range []string{"if", "I64", "Sum"} {
		if !contains(labels, want) {
			t.Errorf("completion missing %q", want)
		}
	}
}

func contains(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}
