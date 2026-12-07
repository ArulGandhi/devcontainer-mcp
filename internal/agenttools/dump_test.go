package agenttools

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/ArulGandhi/devcontainer-mcp/internal/boxes"
	"github.com/ArulGandhi/devcontainer-mcp/internal/mcp"
	"github.com/ArulGandhi/devcontainer-mcp/internal/workspace"
)

// ChatGPT rejects the whole tool list when one schema is invalid, so check every schema strictly.
func TestToolSchemasAreStrictJSONSchema(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ws, err := workspace.Open(t.TempDir(), "https://x.example", []string{"claude", "codex"}, []byte("0123456789abcdef0123456789abcdef"), log)
	if err != nil {
		t.Fatal(err)
	}
	ws.Sched = boxes.NewScheduler(log)
	s, err := mcp.NewServer(New("codex", ws), log, 4)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(s.Handle(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)))
	var resp struct {
		Result struct {
			Tools []struct {
				Name        string         `json:"name"`
				InputSchema map[string]any `json:"inputSchema"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil || len(resp.Result.Tools) == 0 {
		t.Fatalf("tools/list: %v %s", err, raw)
	}
	var check func(name, path string, s map[string]any)
	check = func(name, path string, s map[string]any) {
		if r, ok := s["required"]; ok {
			list, ok := r.([]any)
			if !ok {
				t.Errorf("%s %s: required is %T, want an array", name, path, r)
			}
			props, _ := s["properties"].(map[string]any)
			for _, k := range list {
				if _, ok := props[k.(string)]; !ok {
					t.Errorf("%s %s: required %v is not a property", name, path, k)
				}
			}
		}
		if s["type"] == "array" && s["items"] == nil {
			t.Errorf("%s %s: array without items", name, path)
		}
		props, _ := s["properties"].(map[string]any)
		for k, v := range props {
			if m, ok := v.(map[string]any); ok {
				check(name, path+"."+k, m)
			}
		}
		if m, ok := s["items"].(map[string]any); ok {
			check(name, path+"[]", m)
		}
	}
	if !strings.Contains(string(raw), `"name":"boxes"`) {
		t.Fatal("boxes tool missing")
	}
	for _, tool := range resp.Result.Tools {
		if tool.InputSchema["type"] != "object" {
			t.Errorf("%s: input schema type %v", tool.Name, tool.InputSchema["type"])
		}
		check(tool.Name, "", tool.InputSchema)
	}
}
