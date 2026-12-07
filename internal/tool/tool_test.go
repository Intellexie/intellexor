package tool

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/Intellexie/intellexor/internal/store"
)

type stubTool struct {
	name string
	out  string
}

func (s *stubTool) Name() string           { return s.name }
func (s *stubTool) Description() string    { return "stub" }
func (s *stubTool) Schema() map[string]any { return map[string]any{} }
func (s *stubTool) Run(c *Ctx, args json.RawMessage) (Result, error) {
	return Result{Output: s.out, Metadata: map[string]any{}}, nil
}

// A search (grep/glob) returning more than SearchOutputLimit characters must
// fail with a scope-tighter error instead of feeding the payload into the
// model's context.
func TestSearchOutputTooLarge(t *testing.T) {
	os.Setenv("INTELLEXOR_DATA", t.TempDir())
	store.ResetDataDirForTest()

	big := strings.Repeat("x", SearchOutputLimit+1)
	r := NewRegistry(&stubTool{name: "grep", out: big})
	_, err := r.RunWithValidation(&Ctx{}, "grep", json.RawMessage(`{}`))
	if err == nil {
		t.Fatal("oversized grep: want error")
	}
	msg := err.Error()
	for _, want := range []string{"too large", "grep", "Scope it tighter"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error message missing %q: %s", want, msg)
		}
	}
	if strings.Contains(msg, big) {
		t.Error("error message must not embed the full output")
	}
}

// Same for glob.
func TestGlobOutputTooLarge(t *testing.T) {
	os.Setenv("INTELLEXOR_DATA", t.TempDir())
	store.ResetDataDirForTest()

	big := strings.Repeat("p\n", SearchOutputLimit)
	r := NewRegistry(&stubTool{name: "glob", out: big})
	if _, err := r.RunWithValidation(&Ctx{}, "glob", json.RawMessage(`{}`)); err == nil {
		t.Fatal("oversized glob: want error")
	}
}

// Small search output passes through untouched.
func TestSearchOutputWithinLimit(t *testing.T) {
	os.Setenv("INTELLEXOR_DATA", t.TempDir())
	store.ResetDataDirForTest()

	r := NewRegistry(&stubTool{name: "grep", out: "No files found"})
	res, err := r.RunWithValidation(&Ctx{}, "grep", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("small grep: %v", err)
	}
	if res.Output != "No files found" {
		t.Errorf("output = %q", res.Output)
	}
}

// Non-search tools keep the generic truncation behavior even when large.
func TestNonSearchLargeOutputTruncated(t *testing.T) {
	os.Setenv("INTELLEXOR_DATA", t.TempDir())
	store.ResetDataDirForTest()

	big := strings.Repeat("line\n", MaxLines+10)
	r := NewRegistry(&stubTool{name: "bash", out: big})
	res, err := r.RunWithValidation(&Ctx{}, "bash", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("large bash: %v", err)
	}
	if !strings.Contains(res.Output, "lines truncated") {
		t.Error("want generic truncation, got untruncated output")
	}
}
