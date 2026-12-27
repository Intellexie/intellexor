package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Intellexie/intellexor/internal/config"

	"github.com/Intellexie/intellexor/internal/board"
	"github.com/Intellexie/intellexor/internal/provider"
	"github.com/Intellexie/intellexor/internal/session"
	"github.com/Intellexie/intellexor/internal/store"
	"github.com/Intellexie/intellexor/internal/util"
)

var isGitRootCache = map[string]bool{}

func isGit(dir string) bool {
	if v, ok := isGitRootCache[dir]; ok {
		return v
	}
	_, err := os.Stat(filepath.Join(dir, ".git"))
	v := err == nil
	isGitRootCache[dir] = v
	return v
}

type runOpts struct {
	Async bool
}

func (i *Instance) Prompt(s *session.Session, in PromptInput) (session.WithParts, error) {
	return i.PromptCtx(context.Background(), s, in)
}

func (i *Instance) PromptCtx(parent context.Context, s *session.Session, in PromptInput) (session.WithParts, error) {
	l := i.lock(s.ID)
	l.Lock()
	defer l.Unlock()

	ctx, cancel := context.WithCancel(parent)
	i.setCancel(s.ID, cancel)
	defer func() {
		cancel()
		i.clearCancel(s.ID)
	}()

	return i.runLoop(ctx, s, in)
}

func (i *Instance) runLoop(ctx context.Context, s *session.Session, in PromptInput) (session.WithParts, error) {
	i.SetStatus(s.ID, StatusInfo{"type": "busy"})
	defer i.SetStatus(s.ID, StatusInfo{"type": "idle"})

	// re-read under the session lock so a concurrent revert/unrevert is seen
	i.refresh(s)

	agentName := in.Agent
	if agentName == "" {
		agentName = s.Agent
	}
	if agentName == "" {
		agentName = "build"
	}
	agent, agentErr := i.Agent(agentName)

	providerID, modelID := resolveModelSel(in.Model, s.Model)
	// the agent's own model override (config `agent.X.model`) wins over
	// everything but an explicit selection; "auto" means "no override" —
	// fall through to the global last-selected model
	if providerID == "" && agent.Model != "" && !strings.EqualFold(strings.TrimSpace(agent.Model), "auto") {
		if p, mo, ok := strings.Cut(agent.Model, "/"); ok {
			providerID, modelID = p, mo
		}
	}
	// global last-selected model: what the user last picked in any composer,
	// across sessions, cards, cron runs and subagents — preferred over the
	// static config default and the deterministic pickDefault so a fresh
	// session never lands on an arbitrary provider
	fromLast := false
	lastVariant := ""
	if providerID == "" {
		if p, m, v, ok := LastSelectedModel(); ok {
			providerID, modelID, lastVariant = p, m, v
			fromLast = true
		}
	}
	if providerID == "" {
		if m := config.Merge(i.Directory).Model; m != "" {
			if p, mo, ok := strings.Cut(m, "/"); ok {
				providerID, modelID = p, mo
			}
		}
	}
	resolved, model, rerr := resolveProvider(i, providerID, modelID)
	if agentErr != nil {
		// an unknown agent name must not silently run as another agent —
		// surface it through the same error-card path as provider failures
		agent = AgentDef{Name: agentName, Mode: "primary"}
		rerr = agentErr
	}
	if rerr != nil {
		// The run never started. prompt_async swallows the returned error, so
		// without surfacing it on the wire the user would see nothing at all —
		// no message, no error card, just the idle chime (exactly the "sent a
		// chat and the orchestrator stayed silent" report). Persist the user
		// turn plus an assistant message carrying the error: every open
		// timeline (main and board chat) renders the error card via
		// message.updated, and session.error dots the sidebar row.
		userMsg := session.UserMessage{
			ID:        in.MessageID,
			SessionID: s.ID,
			Role:      "user",
			Time:      session.UserMsgTime{Created: util.Now()},
			Agent:     agentName,
			Format:    in.Format,
			System:    in.System,
			Tools:     in.Tools,
		}
		if userMsg.ID == "" {
			userMsg.ID = util.ID("msg")
		}
		if err := i.Mgr.SaveMessage(s, userMsg); err != nil {
			return session.WithParts{}, rerr
		}
		i.Hub.Publish("message.updated", map[string]any{"sessionID": s.ID, "info": userMsg})
		saveUserParts(i, s, userMsg.ID, in)

		asst := session.AssistantMessage{
			ID:        util.ID("msg"),
			SessionID: s.ID,
			Role:      "assistant",
			ParentID:  userMsg.ID,
			Time:      session.MsgTime{Created: util.Now(), Completed: util.Now()},
			Mode:      agent.Mode,
			Agent:     agentName,
			Path:      session.Path{Cwd: i.Directory, Root: i.Worktree},
			Finish:    "error",
			Error:     session.NewNamedError("ProviderError", map[string]any{"message": rerr.Error()}),
		}
		_ = i.Mgr.SaveMessage(s, asst)
		i.Hub.Publish("message.updated", map[string]any{"sessionID": s.ID, "info": asst})
		i.Hub.Publish("session.error", map[string]any{"sessionID": s.ID, "error": *asst.Error})
		// a card's session that never got started leaves the card blocked,
		// not silently in-progress with a dead session
		if card, ok, _ := board.ForSession(store.ProjectID(i.Directory), s.ID); ok && card.ID != "" {
			markCardBlocked(i, s.ID, rerr.Error())
		}
		return session.WithParts{Info: asst}, rerr
	}
	resolved.Client()

	// continuing a reverted session permanently discards the reverted turns
	if s.Revert != nil {
		i.purgeReverted(s)
	}

	// per-message thinking-effort level: an explicit prompt-input variant
	// wins, else the session's persisted model variant ("" = provider default).
	// When the model itself came from the global last-selected state (the
	// session had none of its own), its recorded variant rides along.
	variant := variantOf(in.Variant, s.Model)
	if variant == "" && fromLast {
		variant = lastVariant
	}

	// the composer's pick becomes the session's model: prompts injected on
	// the user's behalf (alarm wake-ups, board watchers) and compaction
	// resolve from the session, so they must see the model the user last
	// used in the composer — not the one the session was created with. An
	// effort-only change (no model switch) updates the persisted variant the
	// same way. Skipped when nothing changed, to keep prompts off the disk.
	// An explicit user pick also becomes the global last-selected model
	// (UserPick marks composer-driven inputs; server-injected prompts —
	// cards, cron, alarms, subagents — must never overwrite it).
	if sel := in.Model; sel != nil && sel.ProviderID != "" && sel.ModelID != "" {
		if s.Model == nil || s.Model.ProviderID != sel.ProviderID || s.Model.ID != sel.ModelID || s.Model.Variant != variant {
			s.Model = &session.ModelRef{ProviderID: sel.ProviderID, ID: sel.ModelID, Variant: variant}
			if err := i.Mgr.Save(s); err == nil {
				i.Hub.Publish("session.updated", map[string]any{"sessionID": s.ID, "info": *s})
			}
		}
		if in.UserPick {
			recordLastModel(sel.ProviderID, sel.ModelID, variant)
		}
	} else if in.Variant != "" && s.Model != nil && s.Model.Variant != in.Variant {
		s.Model.Variant = in.Variant
		if err := i.Mgr.Save(s); err == nil {
			i.Hub.Publish("session.updated", map[string]any{"sessionID": s.ID, "info": *s})
		}
		if in.UserPick {
			recordLastModel(s.Model.ProviderID, s.Model.ID, in.Variant)
		}
	}

	// user message
	userMsg := session.UserMessage{
		ID:        in.MessageID,
		SessionID: s.ID,
		Role:      "user",
		Time:      session.UserMsgTime{Created: util.Now()},
		Agent:     agentName,
		Model:     session.UserModel{ProviderID: resolved.ID, ModelID: model.ID, Variant: variant},
		Format:    in.Format,
		System:    in.System,
		Tools:     in.Tools,
	}
	if userMsg.ID == "" {
		userMsg.ID = util.ID("msg")
	}
	if err := i.Mgr.SaveMessage(s, userMsg); err != nil {
		return session.WithParts{}, err
	}
	i.Hub.Publish("message.updated", map[string]any{"sessionID": s.ID, "info": userMsg})

	userParts := saveUserParts(i, s, userMsg.ID, in)

	// first-message title generation
	if firstUserMessage(i, s) {
		go i.generateTitle(s, userParts, resolved, model)
	}

	// Claude CLI backend: the `claude` binary owns history and auth, so the
	// turn is a single spawn+resume instead of the HTTP step loop below.
	if resolved.Protocol == "claude-cli" {
		return i.runClaudeTurn(ctx, s, in, resolved, model, agentName, agent, userMsg, variant)
	}

	var asst session.AssistantMessage
	_ = asst
	var stepTools int
	maxSteps := 1000
	if agent.Steps > 0 {
		maxSteps = agent.Steps
	}
	// Retries never stop: a retryable provider error (429/5xx, mid-stream
	// reset, stall) is retried indefinitely on the shared backoff schedule
	// until the endpoint recovers or the session is aborted. Only
	// non-retryable errors (4xx, bad request) end the turn with the error.
	for step := 0; step < maxSteps; step++ {
		if ctx.Err() != nil {
			break
		}
		// opencode compacts proactively before every step (runner/llm.ts +
		// SessionCompaction.due): once the estimated context reaches the
		// window minus its reserve, summarize into a fresh summary while the
		// summary request still fits
		i.autoCompact(ctx, s, resolved, model, agentName)

		// A mid-stream provider failure (connection reset by peer, truncated
		// SSE, stall after partial output) cannot be retried inside the
		// provider client — the text already forwarded would be replayed and
		// duplicated. The step is retried here instead: a fresh assistant
		// message is opened and the request resent. The history rebuild ends
		// with the last user message or tool output (the dead partial turn is
		// excluded from history, see historyFrom), which is exactly what the
		// model needs to continue the run. The failed attempt stays in the
		// transcript with its error and a retry marker. Retryable failures
		// retry forever (abort is the only way out); non-retryable ones end
		// the turn with the error.
		var p *processor
		for attempt := 0; ; attempt++ {
			asst = session.AssistantMessage{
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

			p = newProcessor(i, s, &asst)
			p.runStep(ctx, resolved, model, agentName, agent, in.System, variant)

			if !p.failed || p.aborted || !p.retryable {
				break
			}

			// abort always wins over the backoff sleep
			delay := provider.Backoff(attempt + 1)
			errMsg := "retryable provider error"
			if p.msg.Error != nil {
				if m, ok := p.msg.Error.Data["message"].(string); ok && m != "" {
					errMsg = m
				}
			}
			i.SetStatus(s.ID, StatusInfo{"type": "retry", "attempt": attempt + 1,
				"message": errMsg, "next": util.Now() + delay.Milliseconds()})
			p.publishPart(session.Part{
				ID: util.ID("prt"), SessionID: s.ID, MessageID: asst.ID, Type: "retry",
				Attempt: attempt + 1, Error: p.msg.Error,
				Time: &session.PartTime{Start: util.Now()},
			})
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
			case <-timer.C:
			}
			if ctx.Err() != nil {
				break
			}
			i.SetStatus(s.ID, StatusInfo{"type": "busy"})
		}

		stepTools = p.toolsCalled

		finishStep(i, s, &asst, p)

		// the card's failure handling: a non-retryable provider error marks
		// the card blocked with the error (no model fallback — the card runs
		// the model it is configured with, period). Retryable errors never
		// get here: they are retried forever above.
		if p.failed && !p.aborted {
			errMsg := "provider error"
			if card, ok, _ := board.ForSession(store.ProjectID(i.Directory), s.ID); ok && card.ID != "" {
				if p.msg.Error != nil {
					if m, ok := p.msg.Error.Data["message"].(string); ok && m != "" {
						errMsg = m
					}
				}
				markCardBlocked(i, s.ID, errMsg)
			}
		}

		if p.failed || stepTools == 0 {
			break
		}
	}

	_ = stepTools
	// opencode prunes old tool outputs after each prompt
	// (SessionCompaction.prune) so stale results stop occupying the window
	i.Prune(s)

	msgs, _ := i.Mgr.LoadMessages(s)
	for j := len(msgs) - 1; j >= 0; j-- {
		if a, ok := msgs[j].Info.(session.AssistantMessage); ok && a.ID == asst.ID {
			return msgs[j], nil
		}
	}
	return session.WithParts{Info: asst}, nil
}

func variantOf(v string, sm *session.ModelRef) string {
	if v != "" {
		return v
	}
	if sm != nil {
		return sm.Variant
	}
	return ""
}

// resolveProvider picks and resolves the provider/model for a run: an explicit
// selection wins, then the config default, then a deterministic fallback pick.
// Returns a user-facing error when nothing usable is configured.
func resolveProvider(i *Instance, providerID, modelID string) (*provider.Resolved, provider.Model, error) {
	if providerID == "" {
		all, _ := provider.List(i.Directory)
		providerID = pickDefault(all)
		if providerID == "" {
			return nil, provider.Model{}, errors.New("no providers available. Configure a provider in settings")
		}
	}
	return provider.Resolve(i.Directory, providerID, modelID)
}

// saveUserParts persists and publishes the prompt's parts under the given user
// message (the failure path in runLoop shares the happy path's part handling).
func saveUserParts(i *Instance, s *session.Session, msgID string, in PromptInput) []session.Part {
	var parts []session.Part
	for _, raw := range in.Parts {
		var pi partInput
		if err := json.Unmarshal(raw, &pi); err != nil {
			continue
		}
		p := session.Part{
			ID: pi.ID, SessionID: s.ID, MessageID: msgID,
		}
		if p.ID == "" {
			p.ID = util.ID("prt")
		}
		switch pi.Type {
		case "file":
			p.Type = "file"
			p.Mime = pi.Mime
			p.URL = pi.URL
			p.Filename = pi.Filename
		case "agent":
			p.Type = "agent"
			p.Name = pi.Name
		case "subtask":
			p.Type = "subtask"
			p.Prompt = pi.Prompt
			p.Description = pi.Description
			p.Agent = pi.Agent
		default:
			p.Type = "text"
			p.Text = pi.Text
			if pi.Synthetic != nil {
				p.Synthetic = *pi.Synthetic
			}
			if pi.Ignored != nil {
				p.Ignored = *pi.Ignored
			}
		}
		parts = append(parts, p)
		_ = i.Mgr.SavePart(s, p)
		i.Hub.Publish("message.part.updated", map[string]any{"sessionID": s.ID, "part": p, "time": util.Now()})
	}
	return parts
}

// ---- helpers ----

func resolveModelSel(sel *ModelSel, sm *session.ModelRef) (string, string) {
	if sel != nil && sel.ProviderID != "" && sel.ModelID != "" {
		return sel.ProviderID, sel.ModelID
	}
	if sm != nil && sm.ProviderID != "" && sm.ID != "" {
		return sm.ProviderID, sm.ID
	}
	return "", ""
}

// lastComposerModel returns the model the user last used in this session's
// composer — recorded on the most recent user message — plus its effort
// variant. Prompts injected on the user's behalf (alarm wake-ups, board
// watchers) pass it explicitly so they run on the model the user picked,
// not the one the session was created with. Returns nil when the session
// has no user message carrying a model.
func lastComposerModel(i *Instance, s *session.Session) (*ModelSel, string) {
	msgs, err := i.Mgr.LoadMessages(s)
	if err != nil {
		return nil, ""
	}
	for j := len(msgs) - 1; j >= 0; j-- {
		u, ok := msgs[j].Info.(session.UserMessage)
		if !ok || u.Model.ProviderID == "" || u.Model.ModelID == "" {
			continue
		}
		return &ModelSel{ProviderID: u.Model.ProviderID, ModelID: u.Model.ModelID}, u.Model.Variant
	}
	return nil, ""
}

func firstUserMessage(i *Instance, s *session.Session) bool {
	msgs, err := i.Mgr.LoadMessages(s)
	if err != nil {
		return true
	}
	n := 0
	for _, m := range msgs {
		if u, ok := m.Info.(session.UserMessage); ok && u.ID != "" {
			n++
		}
	}
	return n <= 1
}

func asstID(msgs []session.WithParts) string {
	for j := len(msgs) - 1; j >= 0; j-- {
		if a, ok := msgs[j].Info.(session.AssistantMessage); ok {
			return a.ID
		}
	}
	return ""
}

func messageIDOf(info any) string {
	switch t := info.(type) {
	case session.UserMessage:
		return t.ID
	case session.AssistantMessage:
		return t.ID
	}
	return ""
}

type partInput struct {
	Type        string `json:"type"`
	Text        string `json:"text,omitempty"`
	ID          string `json:"id,omitempty"`
	Synthetic   *bool  `json:"synthetic,omitempty"`
	Ignored     *bool  `json:"ignored,omitempty"`
	Mime        string `json:"mime,omitempty"`
	URL         string `json:"url,omitempty"`
	Filename    string `json:"filename,omitempty"`
	Name        string `json:"name,omitempty"`
	Prompt      string `json:"prompt,omitempty"`
	Description string `json:"description,omitempty"`
	Agent       string `json:"agent,omitempty"`
}

// defaultModelSel resolves the default model for server-side starts
// (scheduler, board tool, done-link, cron): the globally last-selected
// model — what the user last picked in any composer — when there is one,
// else the same pick the web UI's Start button makes when the user has not
// pinned one (refreshProviders): the first connected provider — keyed ones
// first, local runtimes last — with its preferred model. The returned
// variant is the last selection's thinking level ("" when none). Returns
// nil when nothing usable is connected, leaving the choice to the
// prompt-time fallbacks.
func defaultModelSel(dir string) (*ModelSel, string) {
	if p, m, v, ok := LastSelectedModel(); ok {
		return &ModelSel{ProviderID: p, ModelID: m}, v
	}
	all, _ := provider.List(dir)
	for _, id := range provider.SortedKeys(all) {
		r := all[id]
		if mid := provider.PreferredModel(r); mid != "" {
			return &ModelSel{ProviderID: r.ID, ModelID: mid}, ""
		}
	}
	return nil, ""
}

// deterministic default provider pick: keyed providers first, local runtimes last
func pickDefault(all map[string]*provider.Resolved) string {
	pref := []string{"anthropic", "openai", "google", "openrouter", "deepseek", "xai", "groq", "mistral"}
	for _, p := range pref {
		if r, ok := all[p]; ok && r.APIKey != "" {
			return p
		}
	}
	var ids []string
	for id, r := range all {
		if r.APIKey != "" && id != "ollama" && id != "lmstudio" {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	if len(ids) > 0 {
		return ids[0]
	}
	for _, p := range []string{"ollama", "lmstudio"} {
		if _, ok := all[p]; ok {
			return p
		}
	}
	var rest []string
	for id := range all {
		rest = append(rest, id)
	}
	sort.Strings(rest)
	if len(rest) > 0 {
		return rest[0]
	}
	return ""
}
