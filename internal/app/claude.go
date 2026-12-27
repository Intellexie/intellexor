package app

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/Intellexie/intellexor/internal/provider"
	"github.com/Intellexie/intellexor/internal/session"
	"github.com/Intellexie/intellexor/internal/tool"
	"github.com/Intellexie/intellexor/internal/util"
)

// Claude CLI backend ("claude-cli" protocol): each turn spawns
//
//	claude -p --output-format stream-json --verbose --include-partial-messages
//
// in the session's directory with the prompt on stdin and the inherited
// environment. The CLI owns authentication (claude auth login) and the
// conversation history: the session id it reports is stored on the session
// (metadata.claudeSessionID) and passed back via --resume on later turns.
// Stream lines are mapped onto the same chat parts the HTTP providers emit —
// text, reasoning, tool calls (the CLI executes its own tools; we only
// display them), results, retries and errors. Unknown line types are ignored.

// claudeLine is one newline-delimited JSON object of the stream-json output.
// Field names follow the Claude Code headless docs; only the ones we consume
// are declared.
type claudeLine struct {
	Type      string `json:"type"`
	Subtype   string `json:"subtype"`
	SessionID string `json:"session_id"`
	// assistant / user messages
	Message *claudeMsg `json:"message"`
	// stream_event payload (partial message deltas)
	Event json.RawMessage `json:"event"`
	// parent_tool_use_id is non-null for subagent messages, which we skip
	ParentToolUseID json.RawMessage `json:"parent_tool_use_id"`
	// result
	Result    string       `json:"result"`
	IsError   bool         `json:"is_error"`
	Usage     *claudeUsage `json:"usage"`
	TotalCost float64      `json:"total_cost_usd"`
	// system/api_retry
	Attempt      int    `json:"attempt"`
	RetryDelayMs int64  `json:"retry_delay_ms"`
	ErrorStatus  *int   `json:"error_status"`
	Error        string `json:"error"`
}

type claudeMsg struct {
	ID      string        `json:"id"`
	Content []claudeBlock `json:"content"`
}

type claudeBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	ID        string          `json:"id"`          // tool_use
	Name      string          `json:"name"`        // tool_use
	Input     json.RawMessage `json:"input"`       // tool_use
	ToolUseID string          `json:"tool_use_id"` // tool_result
	Content   json.RawMessage `json:"content"`     // tool_result: string or blocks
	IsError   bool            `json:"is_error"`    // tool_result
}

// claudeEvent is the inner event of a stream_event line.
type claudeEvent struct {
	Type  string `json:"type"`
	Index int    `json:"index"`
	Delta struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		Thinking string `json:"thinking"`
	} `json:"delta"`
}

type claudeUsage struct {
	InputTokens              float64 `json:"input_tokens"`
	OutputTokens             float64 `json:"output_tokens"`
	CacheReadInputTokens     float64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens float64 `json:"cache_creation_input_tokens"`
}

// claudeResultMsg is the terminal "result" line of a turn.
type claudeResultMsg struct {
	Subtype   string
	Result    string
	IsError   bool
	Usage     *claudeUsage
	Cost      float64
	SessionID string
}

// runClaudeTurn runs one turn against the claude CLI. It is called from
// runLoop after the user message was persisted, in place of the HTTP step
// loop: the CLI keeps its own history, so no rebuilt conversation is sent —
// only the new user text.
func (i *Instance) runClaudeTurn(
	ctx context.Context,
	s *session.Session,
	in PromptInput,
	resolved *provider.Resolved,
	model provider.Model,
	agentName string,
	agent AgentDef,
	userMsg session.UserMessage,
	variant string,
) (session.WithParts, error) {
	asst := session.AssistantMessage{
		ID:         util.ID("msg"),
		SessionID:  s.ID,
		Role:       "assistant",
		ParentID:   userMsg.ID,
		Time:       session.MsgTime{Created: util.Now()},
		ModelID:    model.ID,
		ProviderID: resolved.ID,
		Mode:       agent.Mode,
		Agent:      agentName,
		Path:       session.Path{Cwd: i.Directory, Root: i.Worktree},
		Variant:    variant,
	}
	_ = i.Mgr.SaveMessage(s, asst)
	i.Hub.Publish("message.updated", map[string]any{"sessionID": s.ID, "info": asst})

	p := newProcessor(i, s, &asst)
	p.publishPart(session.Part{
		ID: util.ID("prt"), SessionID: s.ID, MessageID: asst.ID, Type: "step-start",
	})

	fail := func(msg string) (session.WithParts, error) {
		p.failWith(&provider.StreamError{Message: msg})
		return i.claudeTurnResult(s, asst)
	}

	prompt := claudePromptText(in)
	args := []string{
		"-p",
		"--output-format", "stream-json",
		"--verbose",
		"--include-partial-messages",
	}
	// the placeholder model means "whatever the CLI is set to"; any other
	// model id configured under provider.claude-cli.models is passed through
	if model.ID != "" && model.ID != provider.ClaudeCLIModelID {
		args = append(args, "--model", model.ID)
	}
	if sys := claudeSystemPrompt(agent, in); sys != "" {
		args = append(args, "--append-system-prompt", sys)
	}
	// resume the CLI-side conversation from the previous turn
	if prev := claudeSessionID(s); prev != "" {
		args = append(args, "--resume", prev)
	}

	cmd := exec.Command(resolved.Command, args...)
	cmd.Dir = sessionRoot(s)
	// env is inherited (nil Env means the parent's environment), so the
	// user's claude login, proxies and ANTHROPIC_* settings apply
	cmd.Stdin = strings.NewReader(prompt)
	// A plain pipe we own, not StdoutPipe: Wait() closes a StdoutPipe once
	// the child exits, and Wait runs concurrently (below) — a large final
	// burst of output could then be dropped mid-read and the result line
	// lost. Nothing closes the read end but us, after the read loop.
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		return fail("claude CLI: " + err.Error())
	}
	cmd.Stdout = stdoutW
	var stderr strings.Builder
	cmd.Stderr = &stderr

	// own process group so abort kills the CLI and everything it spawned
	tool.SetPgroup(cmd)
	if err := cmd.Start(); err != nil {
		stdoutR.Close()
		stdoutW.Close()
		return fail("claude CLI: " + err.Error())
	}
	// drop our write end so the reader below sees EOF when the CLI exits
	stdoutW.Close()

	// cancel kills the whole process group
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	go func() {
		<-ctx.Done()
		tool.KillTree(cmd)
	}()

	st := &claudeTurnState{
		p:        p,
		asst:     asst,
		tools:    map[string]*session.Part{},
		openText: map[int]*session.Part{},
	}
	sc := bufio.NewReader(stdoutR)
	for {
		line, rerr := sc.ReadString('\n')
		if line != "" {
			st.handleLine(line)
		}
		if rerr != nil || ctx.Err() != nil {
			break
		}
	}
	stdoutR.Close()
	st.closeOpen()
	exitErr := <-done

	if ctx.Err() != nil {
		p.failAborted()
		return i.claudeTurnResult(s, asst)
	}

	// the result line carries the outcome; a missing one (crash, bad flag,
	// auth failure printed to stderr) is surfaced with the CLI's stderr
	if res := st.result; res != nil {
		sid := st.sessionID
		if sid == "" {
			sid = res.SessionID
		}
		if sid != "" {
			i.saveClaudeSessionID(s, sid)
		}
		if res.IsError {
			msg := res.Result
			if msg == "" {
				msg = "claude CLI error"
			}
			return fail(msg)
		}
		st.finish(res)
		return i.claudeTurnResult(s, asst)
	}

	msg := strings.TrimSpace(stderr.String())
	if msg == "" {
		msg = fmt.Sprintf("claude CLI exited without a result (exit %v)", exitErr)
	}
	return fail(msg)
}

// claudeTurnResult reloads the assistant message so the returned WithParts
// carries the persisted error/finish state.
func (i *Instance) claudeTurnResult(s *session.Session, asst session.AssistantMessage) (session.WithParts, error) {
	i.Prune(s)
	msgs, _ := i.Mgr.LoadMessages(s)
	for j := len(msgs) - 1; j >= 0; j-- {
		if a, ok := msgs[j].Info.(session.AssistantMessage); ok && a.ID == asst.ID {
			return msgs[j], nil
		}
	}
	return session.WithParts{Info: asst}, nil
}

func claudeSessionID(s *session.Session) string {
	if s.Metadata == nil {
		return ""
	}
	if v, ok := s.Metadata["claudeSessionID"].(string); ok {
		return v
	}
	return ""
}

func (i *Instance) saveClaudeSessionID(s *session.Session, sid string) {
	if fresh, err := i.Mgr.Update(s.ID, func(u *session.Session) {
		if u.Metadata == nil {
			u.Metadata = map[string]any{}
		}
		u.Metadata["claudeSessionID"] = sid
	}); err == nil {
		*s = *fresh
	}
}

// claudePromptText extracts the user's prompt: the text parts of the input,
// joined with blank lines (file/agent parts are skipped — the CLI reads the
// project itself).
func claudePromptText(in PromptInput) string {
	var texts []string
	for _, raw := range in.Parts {
		var pi partInput
		if err := json.Unmarshal(raw, &pi); err != nil {
			continue
		}
		if pi.Type == "text" && strings.TrimSpace(pi.Text) != "" {
			texts = append(texts, pi.Text)
		}
	}
	return strings.Join(texts, "\n\n")
}

// claudeSystemPrompt maps the agent persona / extra system text onto the
// CLI's --append-system-prompt (the CLI keeps its own base system prompt).
func claudeSystemPrompt(agent AgentDef, in PromptInput) string {
	var parts []string
	if agent.Prompt != "" {
		parts = append(parts, agent.Prompt)
	}
	if in.System != "" {
		parts = append(parts, in.System)
	}
	return strings.Join(parts, "\n\n")
}

// claudeTurnState accumulates one turn's stream into parts.
type claudeTurnState struct {
	p    *processor
	asst session.AssistantMessage

	sessionID string
	result    *claudeResultMsg

	tools map[string]*session.Part // tool_use id -> live part
	// sawDeltas: any text/thinking delta arrived for this turn. With
	// --include-partial-messages every assistant message is also delivered in
	// full afterwards; without this flag its text blocks would be emitted a
	// second time (duplicated text in the timeline).
	sawDeltas bool
	// streaming text/reasoning parts per content-block index (deltas carry an
	// index, not a part id)
	openText map[int]*session.Part
}

func (st *claudeTurnState) handleLine(line string) {
	line = strings.TrimSpace(line)
	if line == "" {
		return
	}
	var l claudeLine
	if err := json.Unmarshal([]byte(line), &l); err != nil {
		return // not JSON (banner, warning) — ignore
	}
	if l.SessionID != "" {
		st.sessionID = l.SessionID
	}
	// subagent internals: skip everything that belongs to a nested run
	if len(l.ParentToolUseID) > 0 && string(l.ParentToolUseID) != "null" {
		return
	}
	switch l.Type {
	case "system":
		st.handleSystem(l)
	case "assistant":
		st.handleAssistant(l)
	case "user":
		st.handleUser(l)
	case "stream_event":
		st.handleStreamEvent(l)
	case "result":
		st.result = &claudeResultMsg{
			Subtype: l.Subtype, Result: l.Result, IsError: l.IsError,
			Usage: l.Usage, Cost: l.TotalCost, SessionID: l.SessionID,
		}
	}
	// everything else (auth status, hook events, ...) is ignored
}

func (st *claudeTurnState) handleSystem(l claudeLine) {
	if l.Subtype != "api_retry" {
		return // "init" and other system subtypes carry no chat content
	}
	msg := "claude API retry"
	if l.Error != "" {
		msg += ": " + l.Error
	}
	errData := map[string]any{"message": msg, "isRetryable": true}
	if l.ErrorStatus != nil {
		errData["statusCode"] = *l.ErrorStatus
	}
	st.p.publishPart(session.Part{
		ID: util.ID("prt"), SessionID: st.p.s.ID, MessageID: st.asst.ID, Type: "retry",
		Attempt: l.Attempt + 1,
		Error:   session.NewNamedError("APIError", errData),
		Time:    &session.PartTime{Start: util.Now()},
	})
}

func (st *claudeTurnState) handleAssistant(l claudeLine) {
	if l.Message == nil {
		return
	}
	// a new assistant message closes any streaming text/reasoning parts
	st.closeOpen()
	for _, b := range l.Message.Content {
		switch b.Type {
		case "text":
			// text was already streamed via deltas — don't duplicate it
			if !st.sawDeltas && strings.TrimSpace(b.Text) != "" {
				st.emitPart("text", b.Text)
			}
		case "thinking":
			if !st.sawDeltas && strings.TrimSpace(b.Thinking) != "" {
				st.emitPart("reasoning", b.Thinking)
			}
		case "tool_use":
			st.startTool(b)
		}
	}
}

func (st *claudeTurnState) handleUser(l claudeLine) {
	// user messages in the stream carry tool_result blocks for the CLI's own
	// tool executions
	if l.Message == nil {
		return
	}
	for _, b := range l.Message.Content {
		if b.Type == "tool_result" {
			st.finishTool(b)
		}
	}
}

func (st *claudeTurnState) handleStreamEvent(l claudeLine) {
	if len(l.Event) == 0 {
		return
	}
	var ev claudeEvent
	if err := json.Unmarshal(l.Event, &ev); err != nil {
		return
	}
	if ev.Type != "content_block_delta" {
		return
	}
	switch ev.Delta.Type {
	case "text_delta":
		st.sawDeltas = true
		st.deltaPart(ev.Index, "text", ev.Delta.Text)
	case "thinking_delta":
		st.sawDeltas = true
		st.deltaPart(ev.Index, "reasoning", ev.Delta.Thinking)
	}
}

// ---- part emission ----

// deltaPart appends to (or opens) the streaming part for a content-block
// index and publishes the delta event for live rendering.
func (st *claudeTurnState) deltaPart(index int, kind, text string) {
	if text == "" {
		return
	}
	pt, ok := st.openText[index]
	if !ok {
		pt = &session.Part{
			ID: util.ID("prt"), SessionID: st.p.s.ID, MessageID: st.asst.ID, Type: kind,
			Text: "", Time: &session.PartTime{Start: util.Now()},
		}
		st.openText[index] = pt
		st.p.publishPart(*pt)
	}
	pt.Text += text
	st.p.i.Hub.Publish("message.part.delta", map[string]any{
		"sessionID": st.p.s.ID, "messageID": st.asst.ID, "partID": pt.ID, "field": "text", "delta": text,
	})
}

// closeOpen persists the streaming text/reasoning parts (deltas are only
// published as events; the part is written at close, like text-end).
func (st *claudeTurnState) closeOpen() {
	for _, pt := range st.openText {
		end := util.Now()
		pt.Time = &session.PartTime{Start: pt.Time.Start, End: &end}
		st.p.publishPart(*pt)
	}
	st.openText = map[int]*session.Part{}
}

func (st *claudeTurnState) emitPart(kind, text string) {
	end := util.Now()
	st.p.publishPart(session.Part{
		ID: util.ID("prt"), SessionID: st.p.s.ID, MessageID: st.asst.ID, Type: kind,
		Text: text, Time: &session.PartTime{Start: end, End: &end},
	})
}

func (st *claudeTurnState) startTool(b claudeBlock) {
	callID := b.ID
	if callID == "" {
		callID = util.ID("call")
	}
	input := map[string]any{}
	_ = json.Unmarshal(b.Input, &input)
	part := session.Part{
		ID: util.ID("prt"), SessionID: st.p.s.ID, MessageID: st.asst.ID, Type: "tool",
		CallID: callID, Tool: b.Name,
		State: &session.ToolState{
			// the CLI executes the tool itself; by the time we see the call
			// it is already running
			Status: "running", Input: input, Raw: string(b.Input),
			Time: &session.ToolTime{Start: util.Now()},
		},
	}
	st.tools[callID] = &part
	st.p.publishPart(part)
}

func (st *claudeTurnState) finishTool(b claudeBlock) {
	part, ok := st.tools[b.ToolUseID]
	if !ok {
		return // result for a call we never saw — ignore
	}
	end := util.Now()
	state := *part.State
	state.Output = claudeResultText(b.Content)
	state.Time = &session.ToolTime{Start: util.Now(), End: &end}
	if b.IsError {
		state.Status = "error"
		if state.Output == "" {
			state.Output = "tool failed"
		}
		state.Error = state.Output
	} else {
		state.Status = "completed"
	}
	part.State = &state
	st.p.publishPart(*part)
	delete(st.tools, b.ToolUseID)
}

// claudeResultText extracts the text of a tool_result content field, which
// is either a string or an array of content blocks.
func claudeResultText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var blocks []claudeBlock
	if err := json.Unmarshal(raw, &blocks); err == nil {
		var texts []string
		for _, b := range blocks {
			if b.Text != "" {
				texts = append(texts, b.Text)
			}
		}
		return strings.Join(texts, "\n")
	}
	return string(raw)
}

// finish maps the CLI's result message onto the step-finish part and the
// message/session token and cost totals (same bookkeeping as finishStep).
func (st *claudeTurnState) finish(res *claudeResultMsg) {
	usage := &provider.Usage{}
	if res.Usage != nil {
		usage.Input = res.Usage.InputTokens
		usage.Output = res.Usage.OutputTokens
		usage.CacheRead = res.Usage.CacheReadInputTokens
		usage.CacheWrite = res.Usage.CacheCreationInputTokens
	}
	// the CLI reports the client-side cost estimate; prefer it over the
	// (unconfigured) per-token model costs
	if res.Cost > 0 {
		st.p.costOverride = &res.Cost
	}
	st.p.finishStep(provider.StreamEvent{Type: "finish", Finish: "stop", Usage: usage})
}
