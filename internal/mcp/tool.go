package mcp

import (
	"context"
	"encoding/json"
	"errors"
)

type Tool struct {
	Name        string
	Description string
	InputSchema map[string]any
	// Meta is the tool's _meta in tools/list (for example openai/fileParams).
	Meta map[string]any
	// Annotations are hints for clients (readOnlyHint, destructiveHint, ...).
	Annotations map[string]any
	// Run returns plain text. Call, when set, is used instead and can return richer content.
	Run  func(ctx context.Context, args json.RawMessage) (string, error)
	Call func(ctx context.Context, args json.RawMessage) (Result, error)
}

// Result is a tool result with more than text: resource links, embedded files, structured data.
type Result struct {
	Text       string           // first text content item; may be empty when Content has items
	Content    []map[string]any // extra content items, after Text
	Structured any              // structuredContent
	Meta       map[string]any   // _meta (not shown to the model in ChatGPT)
}

// ResourceLink is a content item pointing at a file the client can fetch.
func ResourceLink(uri, name, mimeType, description string, size int64) map[string]any {
	m := map[string]any{"type": "resource_link", "uri": uri, "name": name}
	if mimeType != "" {
		m["mimeType"] = mimeType
	}
	if description != "" {
		m["description"] = description
	}
	if size > 0 {
		m["size"] = size
	}
	return m
}

// EmbeddedBlob is a content item carrying a small file inline, base64-encoded.
func EmbeddedBlob(uri, mimeType, base64Data string) map[string]any {
	return map[string]any{"type": "resource", "resource": map[string]any{"uri": uri, "mimeType": mimeType, "blob": base64Data}}
}

// ErrInvalidParams marks a tool call whose arguments were rejected before anything ran.
// The server reports it as a JSON-RPC invalid-params error; any other Run error becomes a tool result with isError set.
var ErrInvalidParams = errors.New("invalid params")

type sessionKey struct{}

// WithSession returns ctx carrying the MCP session id of the request.
func WithSession(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, sessionKey{}, id)
}

// Session is the MCP session id of the current call, or "".
func Session(ctx context.Context) string {
	s, _ := ctx.Value(sessionKey{}).(string)
	return s
}
