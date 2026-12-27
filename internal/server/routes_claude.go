package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os/exec"
	"strings"
	"time"

	"github.com/Intellexie/intellexor/internal/provider"
)

// testClaudeCLI runs a minimal prompt through the local `claude` CLI to
// verify the installation and login (POST /provider/claude-cli/test). It is
// the "Test connection" button of the provider settings dialog: a short
// prompt with a hard timeout, answering {ok, result} on success or
// {ok: false, error} with the CLI's own error output.
func (s *Server) testClaudeCLI(w http.ResponseWriter, r *http.Request) *apiError {
	in := s.Instance(directoryOf(r))
	command := provider.ClaudeCLICommand(in.Directory)

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, command,
		"-p", "Reply with exactly: OK",
		"--output-format", "json",
	)
	cmd.Dir = in.Directory
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	runErr := cmd.Run()

	if ctx.Err() == context.DeadlineExceeded {
		writeJSON(w, 200, map[string]any{
			"ok":    false,
			"error": "timed out after 30s (is the CLI hanging or not logged in?)",
		})
		return nil
	}
	if runErr != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = runErr.Error()
		}
		writeJSON(w, 200, map[string]any{"ok": false, "error": clipStr(msg, 2000)})
		return nil
	}

	// success output is a JSON object: {result, is_error, session_id, ...}
	var res struct {
		Result    string `json:"result"`
		IsError   bool   `json:"is_error"`
		Subtype   string `json:"subtype"`
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		writeJSON(w, 200, map[string]any{
			"ok":    false,
			"error": "unexpected output: " + clipStr(strings.TrimSpace(out.String()), 500),
		})
		return nil
	}
	if res.IsError {
		writeJSON(w, 200, map[string]any{
			"ok":    false,
			"error": clipStr(res.Result, 2000),
		})
		return nil
	}
	writeJSON(w, 200, map[string]any{
		"ok":        true,
		"result":    res.Result,
		"sessionID": res.SessionID,
	})
	return nil
}

func clipStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
