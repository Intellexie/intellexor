package config

import (
	"os"
	"path/filepath"
	"testing"
)

func writeTemp(t *testing.T, name, content string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// A valid opencode config that uses lenient shapes (string command
// shorthand, string instructions) must not be dropped wholesale: its
// providers and models have to survive the typed decode.
func TestLoadFileLenientOpencodeShapes(t *testing.T) {
	p := writeTemp(t, "opencode.json", `{
  "$schema": "https://opencode.ai/config.json",
  "instructions": "AGENTS.md",
  "commands": { "test": "echo hi" },
  "provider": {
    "custom": {
      "npm": "@ai-sdk/openai-compatible",
      "name": "My Custom",
      "options": { "baseURL": "https://api.example.com/v1" },
      "models": { "my-model": { "name": "My Model", "tool_call": true } }
    }
  }
}`)
	info, err := LoadFile(p)
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	pc, ok := info.Provider["custom"]
	if !ok {
		t.Fatal("provider 'custom' missing")
	}
	if len(pc.Models) != 1 || pc.Models["my-model"] == nil {
		t.Fatalf("model missing: %v", pc.Models)
	}
	if len(info.Instructions) != 1 || info.Instructions[0] != "AGENTS.md" {
		t.Fatalf("instructions not coerced: %v", info.Instructions)
	}
	cmd, ok := info.Commands["test"]
	if !ok || cmd.Template != "echo hi" {
		t.Fatalf("command shorthand not coerced: %+v", info.Commands)
	}
}

// A single unsupported value must not drop the rest of the file.
func TestLoadFileSkipsOnlyPoisonKeys(t *testing.T) {
	p := writeTemp(t, "opencode.json", `{
  "permission": "allow",
  "model": "custom/my-model",
  "provider": {
    "custom": {
      "npm": "@ai-sdk/openai-compatible",
      "options": { "baseURL": "https://api.example.com/v1" },
      "models": { "my-model": {} }
    }
  }
}`)
	info, err := LoadFile(p)
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	if info.Model != "custom/my-model" {
		t.Fatalf("model lost: %q", info.Model)
	}
	if _, ok := info.Provider["custom"]; !ok {
		t.Fatal("provider 'custom' missing")
	}
	if len(info.PermissionRules) != 1 || info.PermissionRules[0].Action != "allow" {
		t.Fatalf("string permission rules lost: %v", info.PermissionRules)
	}
}

// Genuinely broken JSON still returns an error.
func TestLoadFileInvalidJSON(t *testing.T) {
	p := writeTemp(t, "opencode.json", `{ "provider": `)
	if _, err := LoadFile(p); err == nil {
		t.Fatal("expected error for invalid JSON")
	}
}
