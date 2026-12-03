package mcp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestHelperProcess runs a fake MCP server over stdio when the test binary
// is re-executed with GO_HELPER_PROCESS=1 (the classic os/exec test pattern,
// so no external interpreter is needed).
func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_HELPER_PROCESS") != "1" {
		return
	}
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	out := bufio.NewWriter(os.Stdout)
	defer out.Flush()
	for sc.Scan() {
		// decode generically
		var raw map[string]any
		if err := json.Unmarshal(sc.Bytes(), &raw); err != nil {
			continue
		}
		method, _ := raw["method"].(string)
		id, _ := raw["id"].(float64)
		var result any
		switch method {
		case "initialize":
			result = map[string]any{
				"protocolVersion": ProtocolVersion,
				"serverInfo":      map[string]any{"name": "fake", "version": "0.0.1"},
			}
		case "tools/list":
			result = map[string]any{"tools": []map[string]any{{
				"name":        "echo",
				"description": "Echo back the input",
				"inputSchema": map[string]any{
					"type":       "object",
					"properties": map[string]any{"text": map[string]any{"type": "string"}},
					"required":   []string{"text"},
				},
			}}}
		case "tools/call":
			result = map[string]any{
				"content": []map[string]any{{"type": "text", "text": "echoed: " + fmt.Sprint(raw["params"].(map[string]any)["arguments"].(map[string]any)["text"])}},
			}
		default:
			continue
		}
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
		out.WriteString(string(b) + "\n")
		out.Flush()
	}
	os.Exit(0)
}

func waitForStatus(t *testing.T, m *Manager, name, status string) ServerInfo {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		for _, s := range m.Info() {
			if s.Name == name && s.Status.Status == status {
				return s
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("server %q never reached status %q; state: %v", name, status, m.Info())
	return ServerInfo{}
}

func TestStdioServer(t *testing.T) {
	dir := t.TempDir()
	// the helper process is this test binary re-executed with the env var
	// set through the config's "environment" (which also exercises env
	// passthrough to the spawned server)
	writeMCPConfig(t, dir, `{"mcp": {"fake": {"type": "local", "command": [`+
		quote(os.Args[0])+`, "-test.run=TestHelperProcess"], "environment": {"GO_HELPER_PROCESS": "1"}}}}`)
	m := NewManager(dir, nil)
	defer m.Close()

	s := waitForStatus(t, m, "fake", "connected")
	if len(s.Tools) != 1 || s.Tools[0].Name != "echo" {
		t.Fatalf("unexpected tools: %+v", s.Tools)
	}

	cl, ok := m.Client("fake")
	if !ok {
		t.Fatal("client not connected")
	}
	text, isErr, err := cl.CallTool(t.Context(), "echo", json.RawMessage(`{"text":"hi"}`))
	if err != nil || isErr {
		t.Fatalf("call failed: %v isErr=%v", err, isErr)
	}
	if text != "echoed: hi" {
		t.Fatalf("unexpected result %q", text)
	}
	if names := m.ToolNames(); len(names) != 1 || names[0] != "fake_echo" {
		t.Fatalf("unexpected tool names: %v", names)
	}
}

// fakeRemote is a streamable-HTTP MCP server for the httptest suite.
func fakeRemote(t *testing.T) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer tok" {
			t.Errorf("missing header passthrough: %q", got)
		}
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		method, _ := req["method"].(string)
		id, _ := req["id"].(float64)
		w.Header().Set("MCP-Session-Id", "sess-1")
		var result any
		switch method {
		case "initialize":
			result = map[string]any{"serverInfo": map[string]any{"name": "remote"}}
		case "tools/list":
			result = map[string]any{"tools": []map[string]any{{"name": "ping", "description": "ping"}}}
		case "tools/call":
			result = map[string]any{"content": []map[string]any{{"type": "text", "text": "pong"}}, "isError": false}
		default:
			w.WriteHeader(http.StatusAccepted)
			return
		}
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
		w.Header().Set("Content-Type", "application/json")
		w.Write(b)
	}))
}

func TestRemoteServer(t *testing.T) {
	srv := fakeRemote(t)
	defer srv.Close()
	dir := t.TempDir()
	writeMCPConfig(t, dir, `{"mcp": {"rmt": {"type": "remote", "url": "`+srv.URL+`", "headers": {"Authorization": "Bearer tok"}}}}`)

	m := NewManager(dir, nil)
	defer m.Close()
	s := waitForStatus(t, m, "rmt", "connected")
	if len(s.Tools) != 1 || s.Tools[0].Name != "ping" {
		t.Fatalf("unexpected tools: %+v", s.Tools)
	}
	cl, ok := m.Client("rmt")
	if !ok {
		t.Fatal("client not connected")
	}
	text, isErr, err := cl.CallTool(t.Context(), "ping", nil)
	if err != nil || isErr || text != "pong" {
		t.Fatalf("call failed: text=%q isErr=%v err=%v", text, isErr, err)
	}
}

func TestFailedServer(t *testing.T) {
	dir := t.TempDir()
	// nothing listens here
	writeMCPConfig(t, dir, `{"mcp": {"dead": {"type": "remote", "url": "http://127.0.0.1:1/mcp"}}}`)
	m := NewManager(dir, nil)
	defer m.Close()
	s := waitForStatus(t, m, "dead", "failed")
	if s.Status.Error == "" {
		t.Fatal("failed status should carry the error")
	}
	if len(m.ToolNames()) != 0 {
		t.Fatal("failed server must not expose tools")
	}
}

func writeMCPConfig(t *testing.T, dir, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "opencode.json"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func quote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
