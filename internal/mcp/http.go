package mcp

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"slices"
	"time"
)

const Path = "/mcp"

// HTTPHandler serves the MCP endpoint over Streamable HTTP. Every reply is a single JSON object,
// so the server never opens an event stream and answers GET with 405.
func (s *Server) HTTPHandler() http.Handler { return s.HTTPHandlerAt(Path) }

// HTTPHandlerAt is HTTPHandler served at another path.
func (s *Server) HTTPHandlerAt(path string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		// Clients newer than this server (claude.ai sends 2026-07-28) put their own version in the header; the version
		// negotiated at initialize decides behaviour. Refuse only malformed versions and ones older than we speak.
		if v := r.Header.Get("MCP-Protocol-Version"); v != "" && !acceptableVersion(v) {
			s.log.Warn("unsupported MCP-Protocol-Version", "version", v)
			http.Error(w, "unsupported MCP-Protocol-Version", http.StatusBadRequest)
			return
		}
		mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mediaType != "application/json" {
			http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "read request body", http.StatusBadRequest)
			return
		}
		// Sessions are only names: a client that keeps one id per conversation lets tools tell its threads apart.
		sid := r.Header.Get("Mcp-Session-Id")
		if sid == "" && bytes.Contains(body, []byte(`"initialize"`)) {
			sid = newSessionID()
		}
		if sid != "" {
			w.Header().Set("Mcp-Session-Id", sid)
		}
		resp := s.Handle(WithSession(r.Context(), sid), body)
		if resp == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(resp); err != nil {
			s.log.Error("write response", "error", err)
		}
	})
}

func newSessionID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// acceptableVersion: a YYYY-MM-DD version no older than the oldest one this server supports.
func acceptableVersion(v string) bool {
	if _, err := time.Parse("2006-01-02", v); err != nil {
		return false
	}
	return v >= slices.Min(supportedVersions)
}
