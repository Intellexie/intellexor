package server

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Intellexie/intellexor/internal/config"
	"github.com/Intellexie/intellexor/internal/store"
)

// PUT /config/mcp writes an opencode-compatible "mcp" entry into the chosen
// config file, GET /mcp reports the server, and DELETE removes it again.
func TestMCPConfigRoundTrip(t *testing.T) {
	t.Setenv("INTELLEXOR_DATA", t.TempDir())
	store.ResetDataDirForTest()

	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "intellexor.json")
	if err := os.WriteFile(cfgFile, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := New(dir, "test")
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)

	// invalid type is rejected
	code, body := doReq(t, "PUT", ts.URL+"/config/mcp/bad", `{"file": "`+cfgFile+`", "entry": {"type": "wat"}}`)
	if code != 400 {
		t.Fatalf("invalid type: status %d: %s", code, body)
	}

	// a remote server pointing at a closed port is written, listed as
	// failed (not silently dropped), and removable again
	code, body = doReq(t, "PUT", ts.URL+"/config/mcp/bridge0",
		`{"file": "`+cfgFile+`", "entry": {"type": "remote", "url": "http://127.0.0.1:1/mcp", "headers": {"Authorization": "Bearer x"}, "enabled": true}}`)
	if code != 200 {
		t.Fatalf("PUT /config/mcp: status %d: %s", code, body)
	}

	// the written config stays opencode-compatible
	b, err := os.ReadFile(cfgFile)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("written config is not valid JSON: %v", err)
	}
	mcpSec, _ := doc["mcp"].(map[string]any)
	if mcpSec == nil {
		t.Fatalf("no mcp section written: %s", b)
	}
	entry, _ := mcpSec["bridge0"].(map[string]any)
	if entry == nil || entry["url"] != "http://127.0.0.1:1/mcp" {
		t.Fatalf("entry not written: %s", b)
	}

	// GET /mcp lists the server with a status
	var listed map[string]struct {
		Name   string `json:"name"`
		Type   string `json:"type"`
		Status struct {
			Status string `json:"status"`
			Error  string `json:"error"`
		} `json:"status"`
		Tools []json.RawMessage `json:"tools"`
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		code, body = doReq(t, "GET", ts.URL+"/mcp", "")
		if code != 200 {
			t.Fatalf("GET /mcp: status %d: %s", code, body)
		}
		if err := json.Unmarshal(body, &listed); err != nil {
			t.Fatal(err)
		}
		srv, ok := listed["bridge0"]
		if ok && srv.Status.Status == "failed" && srv.Status.Error != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("bridge0 never appeared as failed: %s", body)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// reconnect of an unknown server is a 404
	code, _ = doReq(t, "POST", ts.URL+"/mcp/nope/reconnect", "")
	if code != 404 {
		t.Fatalf("reconnect unknown: status %d", code)
	}

	// DELETE removes the entry and the server disappears from /mcp
	code, body = doReq(t, "DELETE", ts.URL+"/config/mcp/bridge0?file="+cfgFile, "")
	if code != 200 {
		t.Fatalf("DELETE /config/mcp: status %d: %s", code, body)
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		code, body = doReq(t, "GET", ts.URL+"/mcp", "")
		if !strings.Contains(string(body), "bridge0") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("bridge0 still listed after delete: %s", body)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// configEntries exposes the mcp section so the settings dialog can show
// which file defines each server.
func TestConfigEntriesIncludesMCP(t *testing.T) {
	t.Setenv("INTELLEXOR_DATA", t.TempDir())
	store.ResetDataDirForTest()

	dir := t.TempDir()
	cfg := `{"mcp": {"bridge0": {"type": "remote", "url": "https://localhost:8080/mcp/v1/server", "headers": {"Authorization": "Bearer xxxxx"}, "enabled": true}}}`
	if err := os.WriteFile(filepath.Join(dir, "intellexor.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}

	s := New(dir, "test")
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)

	code, body := doReq(t, "GET", ts.URL+"/config/entries", "")
	if code != 200 {
		t.Fatalf("GET /config/entries: status %d: %s", code, body)
	}
	var out struct {
		MCP map[string]struct {
			File   string         `json:"file"`
			Config map[string]any `json:"config"`
		} `json:"mcp"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	e, ok := out.MCP["bridge0"]
	if !ok {
		t.Fatalf("mcp section missing from /config/entries: %s", body)
	}
	if e.Config["url"] != "https://localhost:8080/mcp/v1/server" {
		t.Fatalf("mcp entry fields lost: %v", e.Config)
	}
	if e.Config["headers"] == nil {
		t.Fatalf("mcp headers lost: %v", e.Config)
	}
	_ = config.InvalidateGlobal
}
