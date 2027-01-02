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

// Retry resumes the turn that ended in failedID without saving the user's
// message again. A failed attempt with completed tools is retained so the new
// step resumes from those results; otherwise it is replaced. Text, attachments,
// agent, model and thinking effort are preserved. Only the latest visible
// message can be retried: retrying an older failure would discard newer turns.
func (i *Instance) Retry(s *session.Session, failedID string) (session.WithParts, error) {
	wp, err := i.startRetry(s, failedID)
	if err != nil {
		return session.WithParts{}, err
	}
	return wp()
}

// RetryAsync validates and starts a manual retry before returning, then runs
// it in the background. Marking the session busy during the handoff closes the
// gap between HTTP validation and the background run, so another prompt cannot
// slip in after the endpoint has returned 204.
func (i *Instance) RetryAsync(s *session.Session, failedID string) error {
	wp, err := i.startRetry(s, failedID)
	if err != nil {
		return err
	}
	go func() { _, _ = wp() }()
	return nil
}

// startRetry validates and prepares a retry while holding the session lock.
// The returned function executes the prepared run and releases the lock.
func (i *Instance) startRetry(s *session.Session, failedID string) (func() (session.WithParts, error), error) {
	// Validate before touching a pending question or run. A stale/invalid
	// retry must not dismiss the user's question or abort active work.
	supersededRun, userMsg, failedParts, err := i.validateRetry(s, failedID)
	if err != nil {
		return nil, err
	}
	if supersededRun != 0 && !i.supersedeQuestionRun(s.ID, supersededRun) {
		return nil, errors.New("session is already running")
	}
	l := i.lock(s.ID)
	l.Lock()

	fresh, err := i.Mgr.Find(s.ID)
	if err != nil {
		l.Unlock()
		return nil, err
	}
	*s = *fresh
	if err := i.validateRetryLocked(s, failedID, supersededRun); err != nil {
		l.Unlock()
		return nil, err
	}
	// Cancellation can finish the old attempt and flush its final tool parts.
	// Reload the turn under the session lock before deciding whether the failed
	// attempt must be replaced or retained for its completed tool results.
	userMsg, failedParts, err = i.validatedRetryTurn(s, failedID, supersededRun != 0)
	if err != nil {
		l.Unlock()
		return nil, err
	}
	// Validation succeeded: this explicit retry resumes the card before the
	// new run. Question resolution above never counts as an answer.
	resumeBlockedCard(i, s.ID)

	ctx, cancel := context.WithCancel(context.Background())
	runID := i.beginRun(s.ID, cancel)
	// Claim the session before releasing its lock. runLoop's busy status is
	// idempotent; this also makes the retry visible to Stop immediately.
	i.setUserRun(s.ID, runID, true)
	i.SetRunStatus(s.ID, runID, StatusInfo{"type": "busy"})

	in := PromptInput{
		MessageID:    userMsg.ID,
		ResumeUserID: userMsg.ID,
		UserInput:    true,
		Agent:        userMsg.Agent,
		System:       userMsg.System,
		Tools:        userMsg.Tools,
		Format:       userMsg.Format,
		Variant:      userMsg.Model.Variant,
	}
	if userMsg.Model.ProviderID != "" && userMsg.Model.ModelID != "" {
		in.Model = &ModelSel{ProviderID: userMsg.Model.ProviderID, ModelID: userMsg.Model.ModelID}
	}
	// If the failed attempt completed tools, keep it: its tool_use/tool_result
	// pairs are the saved state the next step resumes from. Deleting it would
	// lose that work and could make the model repeat the tools. Otherwise the
	// failed attempt is replaced so its partial output is not replayed.
	if !hasToolResult(failedParts) {
		if err := i.Mgr.DeleteMessage(s, failedID); err != nil {
			cancel()
			i.clearCancel(s.ID, runID)
			i.setUserRun(s.ID, runID, false)
			i.SetRunStatus(s.ID, runID, StatusInfo{"type": "idle"})
			l.Unlock()
			return nil, err
		}
		i.Hub.Publish("message.removed", map[string]any{"sessionID": s.ID, "messageID": failedID})
	}

	return func() (session.WithParts, error) {
		defer l.Unlock()
		defer i.setUserRun(s.ID, runID, false)
		defer func() {
			cancel()
			i.clearCancel(s.ID, runID)
		}()
		return i.runLoop(ctx, s, in, runID)
	}, nil
}

// validateRetry performs the read-only preflight used before superseding a
// parked question. It returns the question run only when every pending
// question belongs to that same current generation, plus the validated turn.
// The latest-message check is repeated under the session lock after any
// cancellation, since aborting the parked run may rewrite its error.
func (i *Instance) validateRetry(s *session.Session, failedID string) (uint64, session.UserMessage, []session.Part, error) {
	fresh, err := i.Mgr.Find(s.ID)
	if err != nil {
		return 0, session.UserMessage{}, nil, err
	}
	if sessionArchived(fresh) {
		return 0, session.UserMessage{}, nil, errors.New("session is archived")
	}
	msgs, err := i.Mgr.LoadMessages(fresh)
	if err != nil {
		return 0, session.UserMessage{}, nil, err
	}
	userMsg, failedParts, err := validateRetryMessages(msgs, failedID)
	if err != nil {
		return 0, session.UserMessage{}, nil, err
	}
	runID, busy := i.runState(s.ID)
	pendingRuns := i.Quest.PendingRunIDs(s.ID)
	if len(pendingRuns) == 0 {
		if busy {
			return 0, session.UserMessage{}, nil, errors.New("session is already running")
		}
		return 0, userMsg, failedParts, nil
	}
	if runID == 0 || !busy {
		return 0, session.UserMessage{}, nil, errors.New("session is already running")
	}
	for _, pendingRun := range pendingRuns {
		if pendingRun == 0 || pendingRun != runID {
			return 0, session.UserMessage{}, nil, errors.New("session is already running")
		}
	}
	return runID, userMsg, failedParts, nil
}

// validateRetryLocked verifies that the preflighted failed message is still
// the latest visible message and that no newer run claimed the session. The
// caller must hold the session lock. supersededRun is nonzero only for the
// exact question generation cancelled by startRetry.
func (i *Instance) validateRetryLocked(s *session.Session, failedID string, supersededRun uint64) error {
	if supersededRun == 0 && i.statusBusy(s.ID) {
		return errors.New("session is already running")
	}
	if supersededRun != 0 {
		runID, busy := i.runState(s.ID)
		if runID != supersededRun && busy {
			return errors.New("session is already running")
		}
	}
	i.refresh(s)
	if sessionArchived(s) {
		return errors.New("session is archived")
	}
	_, _, err := i.validatedRetryTurn(s, failedID, supersededRun != 0)
	return err
}

func (i *Instance) validatedRetryTurn(s *session.Session, failedID string, allowAborted bool) (session.UserMessage, []session.Part, error) {
	msgs, err := i.Mgr.LoadMessages(s)
	if err != nil {
		return session.UserMessage{}, nil, err
	}
	return validateRetryMessagesAllowAborted(msgs, failedID, allowAborted)
}

func validateRetryMessages(msgs []session.WithParts, failedID string) (session.UserMessage, []session.Part, error) {
	return validateRetryMessagesAllowAborted(msgs, failedID, false)
}

func validateRetryMessagesAllowAborted(msgs []session.WithParts, failedID string, allowAborted bool) (session.UserMessage, []session.Part, error) {
	if len(msgs) == 0 || messageIDOf(msgs[len(msgs)-1].Info) != failedID {
		return session.UserMessage{}, nil, errors.New("only the latest failed message can be retried")
	}
	failed, ok := msgs[len(msgs)-1].Info.(session.AssistantMessage)
	if !ok || failed.Error == nil || (!allowAborted && failed.Error.Name == "MessageAbortedError") {
		return session.UserMessage{}, nil, errors.New("message is not a failed assistant turn")
	}
	for j := len(msgs) - 2; j >= 0; j-- {
		if u, ok := msgs[j].Info.(session.UserMessage); ok && u.ID == failed.ParentID {
			return u, msgs[len(msgs)-1].Parts, nil
		}
	}
	return session.UserMessage{}, nil, errors.New("the user message for this turn was not found")
}

func (i *Instance) PromptCtx(parent context.Context, s *session.Session, in PromptInput) (session.WithParts, error) {
	if in.UserInput {
		// Explicit input supersedes a turn parked on a question. Resolve the
		// old question and cancel its run BEFORE taking the session lock;
		// otherwise the new prompt would queue behind the very question the
		// user is trying to answer with a different instruction. Ordinary
		// running tools are left alone: the session lock still serializes them.
		runID, busy := i.runState(s.ID)
		if len(i.Quest.PendingFor(s.ID)) > 0 {
			if runID == 0 || !busy || !i.supersedeQuestionRun(s.ID, runID) {
				return session.WithParts{}, errors.New("session is already running")
			}
		}
		resumeBlockedCard(i, s.ID)
	}
	l := i.lock(s.ID)
	l.Lock()
	defer l.Unlock()

	fresh, err := i.Mgr.Find(s.ID)
	if err != nil {
		return session.WithParts{}, err
	}
	*s = *fresh
	ctx, cancel := context.WithCancel(parent)
	runID := i.beginRun(s.ID, cancel)
	defer func() {
		cancel()
		i.clearCancel(s.ID, runID)
	}()

	return i.runLoop(ctx, s, in, runID)
}

func (i *Instance) runLoop(ctx context.Context, s *session.Session, in PromptInput, runID uint64) (session.WithParts, error) {
	i.setUserRun(s.ID, runID, in.UserInput)
	defer i.setUserRun(s.ID, runID, false)
	i.SetRunStatus(s.ID, runID, StatusInfo{"type": "busy"})
	defer i.SetRunStatus(s.ID, runID, StatusInfo{"type": "idle"})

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
		// message.updated, and session.error dots the sidebar row. A manual
		// retry already has its user turn and must not save it again.
		var userMsg session.UserMessage
		if in.ResumeUserID != "" {
			msgs, err := i.Mgr.LoadMessages(s)
			if err != nil {
				return session.WithParts{}, err
			}
			for _, m := range msgs {
				if u, ok := m.Info.(session.UserMessage); ok && u.ID == in.ResumeUserID {
					userMsg = u
					break
				}
			}
			if userMsg.ID == "" {
				return session.WithParts{}, errors.New("user message to resume was not found")
			}
		} else {
			userMsg = session.UserMessage{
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
		}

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
		if card, ok, _ := board.ForSession(s.ProjectID, s.ID); ok && card.ID != "" {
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

	// user message: a manual retry resumes the stored turn; an ordinary
	// prompt creates and publishes a new one.
	var userMsg session.UserMessage
	var userParts []session.Part
	if in.ResumeUserID != "" {
		msgs, err := i.Mgr.LoadMessages(s)
		if err != nil {
			return session.WithParts{}, err
		}
		found := false
		for _, m := range msgs {
			if u, ok := m.Info.(session.UserMessage); ok && u.ID == in.ResumeUserID {
				userMsg = u
				userParts = m.Parts
				found = true
				break
			}
		}
		if !found {
			return session.WithParts{}, errors.New("user message to resume was not found")
		}
	} else {
		userMsg = session.UserMessage{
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
		userParts = saveUserParts(i, s, userMsg.ID, in)
	}

	// first-message title generation
	if in.ResumeUserID == "" && firstUserMessage(i, s) {
		go i.generateTitle(s, userParts, resolved, model)
	}

	// Claude CLI backend: the `claude` binary owns history and auth, so the
	// turn is a single spawn+resume instead of the HTTP step loop below.
	if resolved.Protocol == "claude-cli" {
		if in.ResumeUserID != "" {
			in.Parts = userPromptParts(userParts)
		}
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
		i.autoCompact(ctx, s, resolved, model, agentName, runID)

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
			p.setRunID(runID)
			p.runStep(ctx, resolved, model, agentName, agent, in.System, variant)
			if ctx.Err() != nil {
				break
			}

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
			i.SetRunStatus(s.ID, runID, StatusInfo{"type": "retry", "attempt": attempt + 1,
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
			i.SetRunStatus(s.ID, runID, StatusInfo{"type": "busy"})
		}

		stepTools = p.toolsCalled

		finishStep(i, s, &asst, p)

		// the card's failure handling: a non-retryable provider error marks
		// the card blocked with the error (no model fallback — the card runs
		// the model it is configured with, period). Retryable errors never
		// get here: they are retried forever above.
		if p.failed && !p.aborted {
			errMsg := "provider error"
			if card, ok, _ := board.ForSession(s.ProjectID, s.ID); ok && card.ID != "" {
				if p.msg.Error != nil {
					if m, ok := p.msg.Error.Data["message"].(string); ok && m != "" {
						errMsg = m
					}
				}
				markCardBlocked(i, s.ID, errMsg)
			}
		}

		if p.failed || stepTools == 0 || ctx.Err() != nil {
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

// userPromptParts converts stored user parts back to prompt input for the
// Claude CLI backend, which reads the prompt text rather than rebuilt history.
func userPromptParts(parts []session.Part) []json.RawMessage {
	var out []json.RawMessage
	for _, p := range parts {
		pi := partInput{Type: p.Type, Text: p.Text, Mime: p.Mime, URL: p.URL, Filename: p.Filename}
		raw, err := json.Marshal(pi)
		if err == nil {
			out = append(out, raw)
		}
	}
	return out
}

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
