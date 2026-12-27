package server

import (
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Intellexie/intellexor/internal/store"
)

// POST /provider/claude-cli/test runs a minimal prompt through the configured
// claude CLI (a fake here) and reports success or the CLI's error.
func TestClaudeTestConnection(t *testing.T) {
	t.Setenv("INTELLEXOR_DATA", t.TempDir())
	store.ResetDataDirForTest()

	// writeFake writes an executable fake claude script, returns its path.
	writeFake := func(body string) string {
		path := filepath.Join(t.TempDir(), "claude")
		if err := os.WriteFile(path, []byte("#!/bin/sh\ncat > /dev/null\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	okFake := writeFake(`echo '{"result":"OK","is_error":false,"subtype":"success","session_id":"s1"}'
`)
	failFake := writeFake(`echo "Invalid API key" >&2
exit 1
`)

	for _, tc := range []struct {
		name    string
		command string
		wantOK  bool
		wantIn  string
	}{
		{"ok", okFake, true, "OK"},
		{"cli error", failFake, false, "Invalid API key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cfg := fmt.Sprintf(`{"provider": {"claude-cli": {"api": "claude-cli",
				"options": {"command": %q}}}}`, tc.command)
			if err := os.WriteFile(filepath.Join(dir, "intellexor.json"), []byte(cfg), 0o644); err != nil {
				t.Fatal(err)
			}

			s := New(dir, "test")
			ts := httptest.NewServer(s.Handler())
			defer ts.Close()

			code, body := doReq(t, "POST", ts.URL+"/provider/claude-cli/test", "{}")
			bodyStr := string(body)
			if code != 200 {
				t.Fatalf("status %d: %s", code, bodyStr)
			}
			if tc.wantOK && !strings.Contains(bodyStr, `"ok":true`) {
				t.Fatalf("want ok, got %s", bodyStr)
			}
			if !tc.wantOK && (!strings.Contains(bodyStr, `"ok":false`) || !strings.Contains(bodyStr, tc.wantIn)) {
				t.Fatalf("want ok:false with %q, got %s", tc.wantIn, bodyStr)
			}
		})
	}
}
