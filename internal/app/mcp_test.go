package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Intellexie/intellexor/internal/config"
	"github.com/Intellexie/intellexor/internal/store"
	"github.com/Intellexie/intellexor/internal/tool"
)

// fakeRemoteMCP is a minimal streamable-HTTP MCP server: initialize,
// tools/list and tools/call.
func fakeRemoteMCP(t *testing.T) *httptest.Server {
	return httptest.NewServer(&fakeMCPHandler{t: t})
}

type fakeMCPHandler struct{ t *testing.T }

func (h *fakeMCPHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req map[string]any
	_ = json.NewDecoder(r.Body).Decode(&req)
	method, _ := req["method"].(string)
	id, _ := req["id"].(float64)
	var result any
	switch method {
	case "initialize":
		result = map[string]any{"serverInfo": map[string]any{"name": "fake"}}
	case "tools/list":
		result = map[string]any{"tools": []map[string]any{{
			"name":        "greet",
			"description": "Say hello",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
		}}}
	case "tools/call":
		result = map[string]any{"content": []map[string]any{{"type": "text", "text": "hello from mcp"}}}
	default:
		w.WriteHeader(http.StatusAccepted)
		return
	}
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	w.Header().Set("Content-Type", "application/json")
	w.Write(b)
}

// MCP tools from a connected server must show up in the instance's tool
// list and be runnable through the registry under "<server>_<tool>".
func TestMCPToolsInRegistry(t *testing.T) {
	t.Setenv("INTELLEXOR_DATA", t.TempDir())
	store.ResetDataDirForTest()

	srv := fakeRemoteMCP(t)
	defer srv.Close()

	dir := t.TempDir()
	cfg := `{"mcp": {"demo": {"type": "remote", "url": "` + srv.URL + `"}}}`
	if err := os.WriteFile(filepath.Join(dir, "intellexor.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	config.InvalidateGlobal()

	inst := New(dir)
	defer inst.MCP.Close()

	deadline := time.Now().Add(10 * time.Second)
	for {
		if len(inst.MCP.ToolNames()) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("demo_greet never appeared: %v", inst.MCP.Info())
		}
		time.Sleep(20 * time.Millisecond)
	}

	build, err := inst.Agent("build")
	if err != nil {
		t.Fatal(err)
	}
	names := activeToolNames(dir, build)
	found := false
	for _, n := range names {
		if n == "demo_greet" {
			found = true
		}
	}
	if !found {
		t.Fatalf("demo_greet missing from activeToolNames: %v", names)
	}

	reg := registryFor(inst)
	defs := reg.Defs(names)
	var def *struct{ Name string }
	for _, d := range defs {
		if d.Name == "demo_greet" {
			dd := d
			def = &struct{ Name string }{dd.Name}
		}
	}
	if def == nil {
		t.Fatal("demo_greet missing from registry Defs")
	}

	tl, ok := reg.Get("demo_greet")
	if !ok {
		t.Fatal("registry cannot resolve demo_greet")
	}
	res, err := tl.Run(&tool.Ctx{Directory: dir}, json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if res.Output != "hello from mcp" {
		t.Fatalf("unexpected output %q", res.Output)
	}
}
