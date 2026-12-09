package tool

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Intellexie/intellexor/internal/store"
)

func TestGrepTruncatesLongLinesKeepingMatchVisible(t *testing.T) {
	root := t.TempDir()
	// A minified-style line: 10KB of filler, match buried in the middle.
	var sb strings.Builder
	sb.WriteString("x")
	for i := 0; i < 5000; i++ {
		sb.WriteString("needle")
		break
	}
	line := strings.Repeat("a", 4000) + "NEEDLE_TOKEN" + strings.Repeat("b", 4000)
	path := filepath.Join(root, "blob.js")
	if err := os.WriteFile(path, []byte(line+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := GrepTool{}.Run(&Ctx{Directory: root}, json.RawMessage(`{"pattern":"NEEDLE_TOKEN"}`))
	if err != nil {
		t.Fatal(err)
	}
	out := res.Output
	if !strings.Contains(out, "NEEDLE_TOKEN") {
		t.Fatalf("match not visible in truncated output:\n%s", out)
	}
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, path) {
			if len(l) > maxMatchLine+len(path)+20 {
				t.Fatalf("result line too long (%d bytes): %q", len(l), l)
			}
		}
	}
	if !strings.Contains(out, path+":1: ") {
		t.Fatalf("expected file:line: text format, got:\n%s", out)
	}
}

func TestGrepSkipsDataDir(t *testing.T) {
	root := t.TempDir()
	t.Setenv("INTELLEXOR_DATA", filepath.Join(root, "data"))
	store.ResetDataDirForTest()

	// A match inside the agent's own storage (megabyte-scale single line,
	// like a message JSON blob) and a normal match in the project.
	blob := `{"content":"` + strings.Repeat("x", 1024*1024) + `SECRET_IN_STORAGE"}`
	if err := os.MkdirAll(filepath.Join(root, "data", "storage", "file_backup"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "data", "storage", "file_backup", "msg.json"), []byte(blob), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main // SECRET_IN_CODE\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := GrepTool{}.Run(&Ctx{Directory: root}, json.RawMessage(`{"pattern":"SECRET"}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res.Output, "SECRET_IN_STORAGE") {
		t.Fatalf("data dir leaked into results:\n%.200s", res.Output)
	}
	if !strings.Contains(res.Output, "SECRET_IN_CODE") {
		t.Fatalf("project match missing:\n%s", res.Output)
	}
}

func TestGrepFileLineFormat(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("one\ntwo TARGET two\nthree\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "b.txt"), []byte("TARGET here\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := GrepTool{}.Run(&Ctx{Directory: root}, json.RawMessage(`{"pattern":"TARGET"}`))
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(root, "a.txt") + ":2: two TARGET two"
	if !strings.Contains(res.Output, want) {
		t.Fatalf("missing %q in:\n%s", want, res.Output)
	}
	want = filepath.Join(root, "b.txt") + ":1: TARGET here"
	if !strings.Contains(res.Output, want) {
		t.Fatalf("missing %q in:\n%s", want, res.Output)
	}
}
