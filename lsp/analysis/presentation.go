package analysis

import "github.com/adam-soph/solomon/lsp/protocol"

// HoverFor builds hover content for the identifier word, drawing on the built-in
// type and keyword tables and the program symbol index (which may be nil if no
// clean parse has happened yet). It returns false when word names nothing known.
func HoverFor(word string, ix *Index) (protocol.MarkupContent, bool) {
	if word == "" {
		return protocol.MarkupContent{}, false
	}
	if doc := builtinDoc(word); doc != "" {
		return markdown(codeBlock(word) + "\n\n" + doc), true
	}
	if doc := keywordDoc(word); doc != "" {
		return markdown(codeBlock(word+"  (keyword)") + "\n\n" + doc), true
	}
	if sym, ok := ix.Lookup(word); ok {
		body := codeBlock(sym.Detail)
		if sym.Doc != "" {
			body += "\n\n" + sym.Doc
		}
		return markdown(body), true
	}
	return protocol.MarkupContent{}, false
}

// CompletionItems is the full, context-free suggestion list: every built-in type,
// reserved word, and top-level program symbol (prelude included, when ix is set).
// The editor filters by the typed prefix, so returning everything is fine.
func CompletionItems(ix *Index) []protocol.CompletionItem {
	var items []protocol.CompletionItem
	for _, b := range Builtins {
		items = append(items, protocol.CompletionItem{
			Label:         b.Name,
			Kind:          protocol.CompletionKindStruct,
			Detail:        "built-in type",
			Documentation: b.Doc,
		})
	}
	for _, k := range Keywords {
		items = append(items, protocol.CompletionItem{
			Label:         k.Name,
			Kind:          protocol.CompletionKindKeyword,
			Detail:        "keyword",
			Documentation: k.Doc,
		})
	}
	for _, s := range ix.All() {
		items = append(items, protocol.CompletionItem{
			Label:         s.Name,
			Kind:          s.Kind,
			Detail:        s.Detail,
			Documentation: s.Doc,
		})
	}
	return items
}

// markdown wraps a string as Markdown hover content.
func markdown(s string) protocol.MarkupContent {
	return protocol.MarkupContent{Kind: protocol.Markdown, Value: s}
}

// codeBlock renders s as a fenced HolyC code block.
func codeBlock(s string) string {
	return "```holyc\n" + s + "\n```"
}
