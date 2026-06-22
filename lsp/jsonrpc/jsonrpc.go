// Package jsonrpc implements the JSON-RPC 2.0 base protocol used by LSP: messages
// framed with an HTTP-style Content-Length header over a byte stream (stdin/stdout).
// It knows nothing about LSP method names — it only reads and writes frames — so
// the server package layers method dispatch on top.
package jsonrpc

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
)

// Message is a JSON-RPC 2.0 envelope. A single struct models requests, responses,
// and notifications; which fields are populated tells them apart:
//
//   - request:      ID set, Method set, (Params optional)
//   - notification: ID nil, Method set, (Params optional)
//   - response:     ID set, Method empty, exactly one of Result/Error set
//
// ID is kept as raw JSON because the spec allows it to be a number or a string and
// a response must echo it back verbatim.
type Message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *ResponseError  `json:"error,omitempty"`
}

// IsNotification reports whether the message is a notification (a request with no
// id, to which no response is sent).
func (m *Message) IsNotification() bool { return len(m.ID) == 0 }

// ResponseError is the error object of a JSON-RPC response.
type ResponseError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *ResponseError) Error() string { return e.Message }

// Standard JSON-RPC / LSP error codes the server uses.
const (
	CodeParseError     = -32700
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternalError  = -32603
)

// Conn is a framed JSON-RPC connection over a reader/writer pair. Reads are
// single-threaded (driven by the server's message loop); writes are guarded by a
// mutex so diagnostics published from anywhere cannot interleave with responses.
type Conn struct {
	r  *bufio.Reader
	w  io.Writer
	mu sync.Mutex
}

// NewConn builds a connection that reads frames from r and writes them to w.
func NewConn(r io.Reader, w io.Writer) *Conn {
	return &Conn{r: bufio.NewReader(r), w: w}
}

// Read returns the next message, or io.EOF when the stream closes. It parses the
// Content-Length header block, reads exactly that many body bytes, and unmarshals.
func (c *Conn) Read() (*Message, error) {
	length, err := c.readHeaders()
	if err != nil {
		return nil, err
	}
	body := make([]byte, length)
	if _, err := io.ReadFull(c.r, body); err != nil {
		return nil, err
	}
	var msg Message
	if err := json.Unmarshal(body, &msg); err != nil {
		return nil, fmt.Errorf("jsonrpc: malformed message body: %w", err)
	}
	return &msg, nil
}

// readHeaders consumes the header block up to the blank separator line and returns
// the Content-Length. Other headers (e.g. Content-Type) are ignored.
func (c *Conn) readHeaders() (int, error) {
	length := -1
	for {
		line, err := c.r.ReadString('\n')
		if err != nil {
			return 0, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break // blank line terminates the header block
		}
		name, value, ok := strings.Cut(line, ":")
		if !ok {
			return 0, fmt.Errorf("jsonrpc: malformed header line %q", line)
		}
		if strings.EqualFold(strings.TrimSpace(name), "Content-Length") {
			n, err := strconv.Atoi(strings.TrimSpace(value))
			if err != nil {
				return 0, fmt.Errorf("jsonrpc: bad Content-Length %q: %w", value, err)
			}
			length = n
		}
	}
	if length < 0 {
		return 0, fmt.Errorf("jsonrpc: missing Content-Length header")
	}
	return length, nil
}

// write marshals msg and emits it with the Content-Length frame. It serialises
// concurrent writers.
func (c *Conn) write(msg *Message) error {
	msg.JSONRPC = "2.0"
	body, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, err := fmt.Fprintf(c.w, "Content-Length: %d\r\n\r\n", len(body)); err != nil {
		return err
	}
	_, err = c.w.Write(body)
	return err
}

// Notify sends a notification (no id, no response expected).
func (c *Conn) Notify(method string, params any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	return c.write(&Message{Method: method, Params: raw})
}

// Respond sends a successful response carrying result for the given request id.
func (c *Conn) Respond(id json.RawMessage, result any) error {
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	return c.write(&Message{ID: id, Result: raw})
}

// RespondError sends an error response for the given request id.
func (c *Conn) RespondError(id json.RawMessage, code int, message string) error {
	return c.write(&Message{ID: id, Error: &ResponseError{Code: code, Message: message}})
}
