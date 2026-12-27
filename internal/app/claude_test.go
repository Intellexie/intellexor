package app

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Intellexie/intellexor/internal/session"
	"github.com/Intellexie/intellexor/internal/store"
)

// The claude CLI backend is tested against a fake `claude` binary: a shell
// script that logs its arguments (for --resume assertions), drains stdin and
// prints a stream-json transcript (from $CLAUDE_FAKE_STREAM when set, else a
// default one). Everything here is local — no network, no real CLI.

const defaultFakeStream = `{"type":"system","subtype":"init","session_id":"fake-sid-1"}
{"type":"assistant","message":{"id":"msg_1","content":[{"type":"text","text":"Hello from fake claude"}]}}
{"type":"result","subtype":"success","is_error":false,"result":"Hello from fake claude","session_id":"fake-sid-1","usage":{"input_tokens":10,"output_tokens":5},"total_cost_usd":0.01}
`

// writeFakeClaude writes an executable fake claude script and returns its path.
func writeFakeClaude(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "claude")
	script := `#!/bin/sh
printf '%s\n' "$@" >> "$CLAUDE_FAKE_LOG"
if [ -z "$CLAUDE_FAKE_STDIN" ]; then cat > /dev/null; fi
` + body
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// writeFakeStreamFile writes a stream-json transcript served by the fake.
func writeFakeStreamFile(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stream.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func setupClaudeTest(t *testing.T, command string) (*Instance, *session.Session) {
	t.Helper()
	os.Setenv("INTELLEXOR_DATA", t.TempDir())
	store.ResetDataDirForTest()

	work := t.TempDir()
	cfg := fmt.Sprintf(`{
		"model": "claude-cli/claude-code",
		"provider": {"claude-cli": {"name": "Anthropic Claude (CLI)", "api": "claude-cli",
			"options": {"command": %q}}}
	}`, command)
	if err := os.WriteFile(filepath.Join(work, "intellexor.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}

	i := New(work)
	waitInstanceIdle(t, i)
	s := &session.Session{ProjectID: store.ProjectID(work), Directory: work, Title: "claude test"}
	if err := i.Mgr.Create(s); err != nil {
		t.Fatal(err)
	}
	return i, s
}

func textPartsOf(t *testing.T, i *Instance, s *session.Session, msgID string) []session.Part {
	t.Helper()
	msgs, err := i.Mgr.LoadMessages(s)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if a, ok := m.Info.(session.AssistantMessage); ok && a.ID == msgID {
			return m.Parts
		}
	}
	return nil
}

func TestClaudeTurnBasicAndResume(t *testing.T) {
	t.Setenv("CLAUDE_FAKE_LOG", filepath.Join(t.TempDir(), "args.log"))
	script := writeFakeClaude(t, `if [ -n "$CLAUDE_FAKE_STREAM" ] && [ -f "$CLAUDE_FAKE_STREAM" ]; then cat "$CLAUDE_FAKE_STREAM"; else cat <<'EOF'
`+defaultFakeStream+`EOF
fi`)
	i, s := setupClaudeTest(t, script)

	res, err := i.Prompt(s, textInput("hi there"))
	if err != nil {
		t.Fatal(err)
	}
	asst := res.Info.(session.AssistantMessage)
	if asst.Finish != "stop" {
		t.Fatalf("finish = %q, want stop (error: %v)", asst.Finish, asst.Error)
	}
	if asst.Cost < 0.01 {
		t.Fatalf("cost = %v, want the CLI's total_cost_usd", asst.Cost)
	}
	if asst.Tokens.Input != 10 || asst.Tokens.Output != 5 {
		t.Fatalf("tokens = %+v, want in=10 out=5", asst.Tokens)
	}

	// text part, exactly once (no delta/full-message duplication)
	var texts []string
	for _, p := range res.Parts {
		if p.Type == "text" {
			texts = append(texts, p.Text)
		}
	}
	if len(texts) != 1 || texts[0] != "Hello from fake claude" {
		t.Fatalf("text parts = %q, want exactly [Hello from fake claude]", texts)
	}

	// the CLI's session id is stored for --resume
	if got := s.Metadata["claudeSessionID"]; got != "fake-sid-1" {
		t.Fatalf("claudeSessionID = %v, want fake-sid-1", got)
	}

	// second turn resumes the CLI-side conversation
	if _, err := i.Prompt(s, textInput("again")); err != nil {
		t.Fatal(err)
	}
	log, err := os.ReadFile(os.Getenv("CLAUDE_FAKE_LOG"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(log), "--resume") || !strings.Contains(string(log), "fake-sid-1") {
		t.Fatalf("second invocation args missing --resume fake-sid-1: %s", log)
	}
	if n := countArgLine(string(log), "-p"); n != 2 {
		t.Fatalf("expected two -p invocations, log: %s", log)
	}
}

// countArgLine counts lines exactly equal to arg (the fake logs one arg per
// line).
func countArgLine(log, arg string) int {
	n := 0
	for _, l := range strings.Split(log, "\n") {
		if l == arg {
			n++
		}
	}
	return n
}

func TestClaudeTurnToolsDeltasAndLargeLines(t *testing.T) {
	t.Setenv("CLAUDE_FAKE_LOG", filepath.Join(t.TempDir(), "args.log"))
	big := strings.Repeat("x", 2<<20) // 2 MiB single line: must not be truncated
	stream := writeFakeStreamFile(t,
		`{"type":"system","subtype":"init","session_id":"fake-sid-2"}`,
		`{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"streamed text"}},"session_id":"fake-sid-2","parent_tool_use_id":null}`,
		`{"type":"stream_event","event":{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"`+big+`"}},"session_id":"fake-sid-2","parent_tool_use_id":null}`,
		`{"type":"assistant","message":{"id":"msg_1","content":[{"type":"text","text":"streamed text"},{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"ls"}}]}}`,
		`{"type":"user","message":{"id":"u1","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"file1\nfile2"}]},"session_id":"fake-sid-2","parent_tool_use_id":null}`,
		`{"type":"result","subtype":"success","is_error":false,"result":"done","session_id":"fake-sid-2","usage":{"input_tokens":1,"output_tokens":1}}`,
	)
	script := writeFakeClaude(t, `cat "$CLAUDE_FAKE_STREAM"`)
	t.Setenv("CLAUDE_FAKE_STREAM", stream)
	i, s := setupClaudeTest(t, script)

	res, err := i.Prompt(s, textInput("do things"))
	if err != nil {
		t.Fatal(err)
	}
	asst := res.Info.(session.AssistantMessage)
	if asst.Finish != "stop" {
		t.Fatalf("finish = %q (error %v)", asst.Finish, asst.Error)
	}

	var texts []string
	var tool *session.Part
	for _, p := range res.Parts {
		switch p.Type {
		case "text":
			texts = append(texts, p.Text)
		case "tool":
			tool = &p
		}
	}
	// streamed text appears once — the full assistant message must not
	// duplicate the delta-emitted text
	if len(texts) != 2 || texts[0] != "streamed text" || len(texts[1]) != len(big) {
		t.Fatalf("text parts wrong: n=%d first=%q bigLen=%d", len(texts), firstOf(texts), len(big))
	}
	if tool == nil || tool.CallID != "toolu_1" || tool.Tool != "Bash" {
		t.Fatalf("tool part missing: %+v", tool)
	}
	if tool.State.Status != "completed" || tool.State.Output != "file1\nfile2" {
		t.Fatalf("tool state = %+v", tool.State)
	}
}

func firstOf(ss []string) string {
	if len(ss) == 0 {
		return ""
	}
	if len(ss[0]) > 40 {
		return ss[0][:40] + "..."
	}
	return ss[0]
}

func TestClaudeTurnErrorSurfacesCLIStderr(t *testing.T) {
	t.Setenv("CLAUDE_FAKE_LOG", filepath.Join(t.TempDir(), "args.log"))
	script := writeFakeClaude(t, `echo "not logged in" >&2
exit 1`)
	i, s := setupClaudeTest(t, script)

	res, err := i.Prompt(s, textInput("hi"))
	if err != nil {
		t.Fatal(err)
	}
	asst := res.Info.(session.AssistantMessage)
	if asst.Finish != "error" || asst.Error == nil {
		t.Fatalf("finish = %q error = %v, want an error", asst.Finish, asst.Error)
	}
	if m, _ := asst.Error.Data["message"].(string); !strings.Contains(m, "not logged in") {
		t.Fatalf("error message = %q, want the CLI's stderr", m)
	}
}

func TestClaudeTurnAbortKillsProcessGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pids")
	t.Setenv("CLAUDE_FAKE_LOG", filepath.Join(t.TempDir(), "args.log"))
	t.Setenv("CLAUDE_FAKE_PID", pidFile)
	// record the script's own pid and its `sleep` child's pid, then block on
	// the child so both are alive until the abort kills the group
	script := writeFakeClaude(t, `echo $$ > "$CLAUDE_FAKE_PID"
sleep 30 &
echo $! >> "$CLAUDE_FAKE_PID"
wait`)
	i, s := setupClaudeTest(t, script)

	type out struct {
		res session.WithParts
		err error
	}
	done := make(chan out, 1)
	go func() {
		res, err := i.Prompt(s, textInput("hi"))
		done <- out{res, err}
	}()

	// wait until the fake CLI wrote its pids, then abort the session
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(pidFile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fake claude never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	i.Abort(s.ID)

	select {
	case o := <-done:
		asst, ok := o.res.Info.(session.AssistantMessage)
		if !ok {
			t.Fatalf("result info not an assistant message: %v", o.res.Info)
		}
		if asst.Error == nil || asst.Error.Name != "MessageAbortedError" {
			t.Fatalf("error = %+v, want MessageAbortedError", asst.Error)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("prompt did not return after abort")
	}

	// the whole process group is really gone (the script's sleep child
	// included): neither recorded pid may still be running. A SIGKILLed
	// orphan can linger as an unreaped zombie, which kill -0 still accepts —
	// so check the /proc state instead.
	pids := strings.Fields(string(mustRead(t, pidFile)))
	if len(pids) != 2 {
		t.Fatalf("expected 2 pids in %s, got %q", pidFile, pids)
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		alive := 0
		for _, pid := range pids {
			if procRunning(pid) {
				alive++
			}
		}
		if alive == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d process(es) of the claude group survived the abort", alive)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// procRunning reports whether pid names a live (non-zombie) process.
func procRunning(pid string) bool {
	b, err := os.ReadFile("/proc/" + pid + "/stat")
	if err != nil {
		return false // gone
	}
	// state is the field after the comm in parentheses
	s := string(b)
	i := strings.LastIndex(s, ")")
	if i < 0 || i+2 >= len(s) {
		return true
	}
	return s[i+2] != 'Z'
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestClaudeTurnResultIsError(t *testing.T) {
	t.Setenv("CLAUDE_FAKE_LOG", filepath.Join(t.TempDir(), "args.log"))
	script := writeFakeClaude(t, `cat <<'EOF'
{"type":"system","subtype":"init","session_id":"fake-sid-9"}
{"type":"result","subtype":"success","is_error":true,"result":"rate limited","session_id":"fake-sid-9"}
EOF`)
	i, s := setupClaudeTest(t, script)

	res, err := i.Prompt(s, textInput("hi"))
	if err != nil {
		t.Fatal(err)
	}
	asst := res.Info.(session.AssistantMessage)
	if asst.Finish != "error" || asst.Error == nil {
		t.Fatalf("finish = %q error = %v, want an error", asst.Finish, asst.Error)
	}
	if m, _ := asst.Error.Data["message"].(string); m != "rate limited" {
		t.Fatalf("error message = %q, want the result text", m)
	}
	// the session id is still captured for resume
	if s.Metadata["claudeSessionID"] != "fake-sid-9" {
		t.Fatalf("claudeSessionID = %v", s.Metadata["claudeSessionID"])
	}
}

// The prompt must reach the CLI via stdin (not argv) and the process must run
// in the session directory.
func TestClaudeTurnStdinPromptAndWorkdir(t *testing.T) {
	promptFile := filepath.Join(t.TempDir(), "stdin.txt")
	t.Setenv("CLAUDE_FAKE_LOG", filepath.Join(t.TempDir(), "args.log"))
	t.Setenv("CLAUDE_FAKE_STDIN", promptFile)
	t.Setenv("CLAUDE_FAKE_CWD", filepath.Join(t.TempDir(), "cwd"))
	script := writeFakeClaude(t, `cat > "$CLAUDE_FAKE_STDIN"
pwd > "$CLAUDE_FAKE_CWD"
cat <<'EOF'
{"type":"result","subtype":"success","is_error":false,"result":"ok","session_id":"s","usage":{"input_tokens":1,"output_tokens":1}}
EOF`)
	i, s := setupClaudeTest(t, script)

	if _, err := i.Prompt(s, textInput("the prompt text")); err != nil {
		t.Fatal(err)
	}
	stdin, _ := os.ReadFile(promptFile)
	if strings.TrimSpace(string(stdin)) != "the prompt text" {
		t.Fatalf("stdin = %q, want the prompt", stdin)
	}
	cwd, _ := os.ReadFile(os.Getenv("CLAUDE_FAKE_CWD"))
	if strings.TrimSpace(string(cwd)) != s.Directory {
		t.Fatalf("cwd = %q, want %q", cwd, s.Directory)
	}
}
