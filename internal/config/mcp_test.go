package config

import (
	"os"
	"path/filepath"
	"testing"
)

func writeCfg(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestMCPServersParsing(t *testing.T) {
	dir := t.TempDir()
	writeCfg(t, dir, "opencode.json", `{
		// opencode-style config with comments and trailing commas
		"mcp": {
			"bridge0": {
				"type": "remote",
				"url": "https://localhost:8080/mcp/v1/server",
				"headers": { "Authorization": "Bearer xxxxx" },
				"enabled": true
			},
			"off": {
				"type": "remote",
				"url": "https://example.com/mcp",
				"enabled": false
			},
			"newstyle": {
				"type": "remote",
				"url": "https://example.com/mcp",
				"disabled": true
			},
			"fs": {
				"type": "local",
				"command": ["npx", "-y", "server-filesystem", "/tmp"],
				"environment": { "FOO": "bar" }
			},
			"inferred": { "url": "https://example.com/x" }
		}
	}`)
	info, err := LoadFile(filepath.Join(dir, "opencode.json"))
	if err != nil {
		t.Fatal(err)
	}
	servers := info.MCPServers()
	if len(servers) != 5 {
		t.Fatalf("expected 5 servers, got %d: %v", len(servers), servers)
	}

	b := servers["bridge0"]
	if b.Type != "remote" || b.URL != "https://localhost:8080/mcp/v1/server" {
		t.Fatalf("bridge0 misparsed: %+v", b)
	}
	if b.Headers["Authorization"] != "Bearer xxxxx" {
		t.Fatalf("bridge0 headers misparsed: %+v", b.Headers)
	}
	if !b.On() {
		t.Fatal("bridge0 should be on")
	}

	if servers["off"].On() {
		t.Fatal("enabled:false must turn the server off")
	}
	if servers["newstyle"].On() {
		t.Fatal("disabled:true must turn the server off")
	}

	fs := servers["fs"]
	if fs.Type != "local" || len(fs.Command) != 4 || fs.Command[0] != "npx" {
		t.Fatalf("fs misparsed: %+v", fs)
	}
	if fs.Environment["FOO"] != "bar" {
		t.Fatalf("fs environment misparsed: %+v", fs.Environment)
	}
	if !fs.On() {
		t.Fatal("fs should default to on")
	}

	if servers["inferred"].Type != "remote" {
		t.Fatalf("missing type should be inferred from url: %+v", servers["inferred"])
	}
}

func TestMCPServersMerge(t *testing.T) {
	global := t.TempDir()
	project := t.TempDir()
	writeCfg(t, global, "intellexor.json", `{"mcp": {"a": {"type": "remote", "url": "https://a"}}}`)
	writeCfg(t, project, "opencode.json", `{"mcp": {"b": {"type": "local", "command": ["x"]}}}`)
	SetGlobalCandidatesForTest([]string{filepath.Join(global, "intellexor.json")})
	defer SetGlobalCandidatesForTest(nil)

	merged := Merge(project)
	servers := merged.MCPServers()
	if len(servers) != 2 {
		t.Fatalf("expected merged servers a+b, got %v", servers)
	}
	if servers["a"].URL != "https://a" || len(servers["b"].Command) != 1 {
		t.Fatalf("merge lost fields: %+v", servers)
	}
}
