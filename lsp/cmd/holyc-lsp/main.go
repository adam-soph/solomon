// Command holyc-lsp is a Language Server Protocol server for HolyC. It speaks LSP
// over stdin/stdout and drives the solomon/hcc front-end (lex -> preprocess ->
// parse -> sema -> layout) to provide live diagnostics, a document outline,
// hover, and completion.
//
// Editors launch it as a child process and talk to it over the pipe; it is not run
// interactively. Logs go to stderr so they never corrupt the protocol stream on
// stdout.
//
// The -target flag (or HOLYC_TARGET) overrides the target triple used to seed the
// preprocessor's predefined macros; by default the host's triple is used.
package main

import (
	"flag"
	"log"
	"os"

	"github.com/adam-soph/solomon/lsp/jsonrpc"
	"github.com/adam-soph/solomon/lsp/server"
)

func main() {
	target := flag.String("target", os.Getenv("HOLYC_TARGET"), "target triple (arch-vendor-os); defaults to host")
	flag.Parse()

	logger := log.New(os.Stderr, "holyc-lsp: ", log.LstdFlags)
	conn := jsonrpc.NewConn(os.Stdin, os.Stdout)
	srv := server.New(conn, logger, *target)

	logger.Println("started")
	if err := srv.Run(); err != nil {
		logger.Fatalf("fatal: %v", err)
	}
	logger.Println("stopped")
}
