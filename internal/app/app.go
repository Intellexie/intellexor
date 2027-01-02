package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"

	"github.com/Intellexie/intellexor/internal/board"
	"github.com/Intellexie/intellexor/internal/bus"
	"github.com/Intellexie/intellexor/internal/config"
	"github.com/Intellexie/intellexor/internal/mcp"
	"github.com/Intellexie/intellexor/internal/permission"
	"github.com/Intellexie/intellexor/internal/question"
	"github.com/Intellexie/intellexor/internal/session"
)

type Instance struct {
	Directory string
	Worktree  string
	Hub       *bus.Hub

	Mgr       *session.Manager
	Perms     *permission.Service
	Quest     *question.Service
	MCP       *mcp.Manager
	mu        sync.Mutex
	statuses  map[string]StatusInfo
	locks     map[string]*sync.Mutex
	cancels   map[string]context.CancelFunc
	cancelRun map[string]uint64
	userRuns  map[string]bool
	runSeq    uint64
	runs      map[string]uint64
	owners    map[string]*Instance
	BaseRules []session.PermissionRule
	UserRules []session.PermissionRule
}

func toRules(rs []config.Rule) []session.PermissionRule {
	var out []session.PermissionRule
	for _, r := range rs {
		out = append(out, session.PermissionRule(r))
	}
	return out
}

// AskChain composes the ruleset for a permission ask in opencode's order:
// defaults, agent builtins, user config — last match wins.
func (i *Instance) AskChain(agentRules []session.PermissionRule) []session.PermissionRule {
	return permission.Merge(i.BaseRules, agentRules, i.UserRules)
}

type StatusInfo map[string]any

type PromptInput struct {
	MessageID string            `json:"messageID,omitempty"`
	Model     *ModelSel         `json:"model,omitempty"`
	Agent     string            `json:"agent,omitempty"`
	NoReply   bool              `json:"noReply,omitempty"`
	Tools     map[string]bool   `json:"tools,omitempty"`
	Format    json.RawMessage   `json:"format,omitempty"`
	System    string            `json:"system,omitempty"`
	Variant   string            `json:"variant,omitempty"`
	Parts     []json.RawMessage `json:"parts"`
	// ResumeUserID continues an existing user turn instead of storing a new
	// one. It is used by manual retry; ordinary prompts leave it empty.
	ResumeUserID string `json:"-"`
	// UserInput marks a prompt explicitly submitted by the user (composer,
	// shell/command, ACP, or manual retry). Server-injected prompts — cards,
	// cron, alarms, watchers and subagents — leave it false so they cannot
	// silently unblock a card waiting for attention. Not decodable from the
	// wire — user-facing entry points set it explicitly.
	UserInput bool `json:"-"`
	// UserPick marks Model/Variant as an explicit composer selection: the
	// pick updates the global last-selected model. Server-injected prompts
	// (board cards, cron runs, alarm wake-ups, subagents) leave it false so
	// their pinned model never overwrites the user's choice. Not decodable
	// from the wire — user-facing entry points set it explicitly.
	UserPick bool `json:"-"`
}

type ModelSel struct {
	ProviderID string `json:"providerID"`
	ModelID    string `json:"modelID"`
}

func New(dir string) *Instance {
	abs, _ := filepath.Abs(dir)
	hub := bus.NewHub()
	mgr := session.NewManager()
	merged := config.Merge(abs)
	inst := &Instance{
		BaseRules: baseRules(),
		UserRules: toRules(merged.PermissionRules),
		Directory: abs,
		Worktree:  gitRoot(abs),
		Hub:       hub,
		Mgr:       mgr,
		Perms:     permission.New(hub, nil),
		Quest:     question.New(hub),
		statuses:  map[string]StatusInfo{},
		locks:     map[string]*sync.Mutex{},
		cancels:   map[string]context.CancelFunc{},
		cancelRun: map[string]uint64{},
		userRuns:  map[string]bool{},
		runs:      map[string]uint64{},
		owners:    map[string]*Instance{},
	}
	inst.Quest.OnChange = func(change question.Change) {
		if change.Pending > 0 {
			reconcileCardAttention(inst, change.SessionID, true)
		} else if change.Answered {
			reconcileCardAttention(inst, change.SessionID, false)
		}
	}
	// MCP servers connect in the background; every status change is
	// broadcast so connected clients refresh the settings dialog.
	inst.MCP = mcp.NewManager(abs, func() {
		hub.Publish("mcp.updated", map[string]any{"directory": abs})
	})
	registerInstance(inst)
	return inst
}

func gitRoot(dir string) string {
	cur := dir
	for {
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return dir
		}
		cur = parent
	}
}

func (i *Instance) lock(sessionID string) *sync.Mutex {
	i.mu.Lock()
	defer i.mu.Unlock()
	l, ok := i.locks[sessionID]
	if !ok {
		l = &sync.Mutex{}
		i.locks[sessionID] = l
	}
	return l
}

// beginRun registers a new prompt/compaction generation and its cancellation
// function atomically. The returned ID scopes cancellation and cleanup so an
// older run exiting late cannot clear or cancel a newer run's state.
func (i *Instance) beginRun(sessionID string, cancel context.CancelFunc) uint64 {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.runSeq++
	id := i.runSeq
	i.runs[sessionID] = id
	i.owners[sessionID] = i
	i.cancels[sessionID] = cancel
	i.cancelRun[sessionID] = id
	delete(i.userRuns, sessionID)
	return id
}

func (i *Instance) runState(sessionID string) (uint64, bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	_, busy := i.statuses[sessionID]
	return i.runs[sessionID], busy
}

// isCurrentRun reports whether runID is still the session's latest generation.
// Card runtime writes use this to reject delayed work from an older run.
func (i *Instance) isCurrentRun(sessionID string, runID uint64) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.runs[sessionID] == runID
}

// supersedeQuestionRun resolves a parked question and cancels its run as one
// generation-checked operation. Holding the run-state lock across the question
// check prevents a newer prompt from claiming the session between validation
// and cancellation. Question dismissal does not call back into run state.
func (i *Instance) supersedeQuestionRun(sessionID string, runID uint64) bool {
	i.mu.Lock()
	if i.runs[sessionID] != runID || i.cancelRun[sessionID] != runID {
		i.mu.Unlock()
		return false
	}
	if _, busy := i.statuses[sessionID]; !busy {
		i.mu.Unlock()
		return false
	}
	if !i.Quest.ResolveRun(sessionID, runID) {
		i.mu.Unlock()
		return false
	}
	fn := i.cancels[sessionID]
	i.mu.Unlock()
	if fn != nil {
		fn()
	}
	for _, p := range i.Perms.Pending(sessionID) {
		i.Perms.Reject(context.Background(), p.ID, "Aborted")
	}
	return true
}

// clearCancel removes fn only if the session is still on the given run.
func (i *Instance) clearCancel(sessionID string, runID uint64) {
	i.mu.Lock()
	if i.runs[sessionID] == runID {
		delete(i.cancels, sessionID)
		delete(i.cancelRun, sessionID)
	}
	i.mu.Unlock()
}

// setUserRun marks the current generation as explicit user work. Clearing is
// likewise generation-scoped; an older automated run cannot erase a newer
// user run's marker.
func (i *Instance) setUserRun(sessionID string, runID uint64, user bool) {
	i.mu.Lock()
	if i.runs[sessionID] != runID {
		i.mu.Unlock()
		return
	}
	if user {
		i.userRuns[sessionID] = true
	} else {
		delete(i.userRuns, sessionID)
	}
	i.mu.Unlock()
}

func (i *Instance) isUserRun(sessionID string) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.userRuns[sessionID]
}

// OwnsSession reports whether this runtime registered the session's latest
// run. Ownership deliberately survives idle cleanup so later prompts, aborts
// and question replies keep using the same locks and event hub.
func (i *Instance) OwnsSession(sessionID string) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.owners[sessionID] == i
}

// ForgetSession drops live run state when the session is permanently deleted.
// The caller holds the session lock; the lock itself is retained so a waiter
// cannot end up synchronizing on a different mutex.
func (i *Instance) ForgetSession(sessionID string) {
	i.mu.Lock()
	delete(i.statuses, sessionID)
	delete(i.cancels, sessionID)
	delete(i.cancelRun, sessionID)
	delete(i.userRuns, sessionID)
	delete(i.runs, sessionID)
	delete(i.owners, sessionID)
	i.mu.Unlock()
}

// ArchiveSession releases pending questions and aborts the run, then waits for
// its cleanup before atomically saving the archived flag and recovering any
// linked active card. mutate can apply other fields from the same request in
// the same read-modify-write.
func (i *Instance) ArchiveSession(s *session.Session, archived int64, mutate ...func(*session.Session)) (*session.Session, error) {
	if archived != 0 {
		i.Quest.ResolveAll(s.ID)
		i.Abort(s.ID)
		l := i.lock(s.ID)
		l.Lock()
		defer l.Unlock()
		// A question can be registered while the aborted run is unwinding.
		i.Quest.ResolveAll(s.ID)
		i.Abort(s.ID)
	}
	fresh, err := i.Mgr.Update(s.ID, func(u *session.Session) {
		u.Time.Archived = &archived
		for _, fn := range mutate {
			fn(u)
		}
	})
	if err != nil {
		return nil, err
	}
	*s = *fresh
	if archived != 0 {
		if _, err := board.RecoverArchivedSession(fresh.ProjectID, fresh.ID); err != nil {
			return nil, err
		}
		publishBoardUpdate(i)
	}
	return fresh, nil
}

// DeleteSession releases pending questions and aborts before removing storage.
// It then takes the session run lock so the aborted prompt finishes its cleanup
// before the directory is removed; this prevents late message/part writes from
// recreating deleted storage.
func (i *Instance) DeleteSession(s *session.Session) error {
	i.Quest.ResolveAll(s.ID)
	i.Abort(s.ID)
	l := i.lock(s.ID)
	l.Lock()
	defer l.Unlock()
	i.Quest.ResolveAll(s.ID)
	i.Abort(s.ID)
	if err := i.Mgr.Delete(s); err != nil {
		return err
	}
	i.ForgetSession(s.ID)
	return nil
}

func (i *Instance) Abort(sessionID string) {
	i.mu.Lock()
	fn := i.cancels[sessionID]
	i.mu.Unlock()
	if fn != nil {
		fn()
	}
	for _, p := range i.Perms.Pending(sessionID) {
		i.Perms.Reject(context.Background(), p.ID, "Aborted")
	}
}

// SetStatus publishes a session status change. SetRunStatus should be used by
// prompt/compaction runs so stale generations cannot overwrite newer state.
func (i *Instance) SetStatus(sessionID string, st StatusInfo) {
	i.setStatus(sessionID, 0, st)
}

// SetRunStatus publishes status only when runID is still the session's current
// generation. runID 0 is accepted for compatibility with external status calls.
func (i *Instance) SetRunStatus(sessionID string, runID uint64, st StatusInfo) {
	i.setStatus(sessionID, runID, st)
}

func (i *Instance) setStatus(sessionID string, runID uint64, st StatusInfo) {
	i.mu.Lock()
	if runID != 0 && i.runs[sessionID] != runID {
		i.mu.Unlock()
		return
	}
	if st["type"] == "idle" {
		delete(i.statuses, sessionID)
	} else {
		i.statuses[sessionID] = st
	}
	i.mu.Unlock()
	i.Hub.Publish("session.status", map[string]any{"sessionID": sessionID, "status": st})
	if st["type"] == "idle" {
		i.Hub.Publish("session.idle", map[string]any{"sessionID": sessionID})
	}
	// keep the session's board card in sync (live status, review stage) —
	// a no-op for sessions without a linked card. The generation is checked
	// again by the card sync so a late event cannot overwrite newer state.
	onSessionStatus(i, sessionID, runID, st)
}

// statusBusy reports whether the session currently holds a non-idle status.
func (i *Instance) statusBusy(sessionID string) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	_, ok := i.statuses[sessionID]
	return ok
}

// clearStatus drops a status without publishing session.idle (and its
// completion chime) — used for the compaction indicator, which is not a
// run worth notifying about. Clients see the end via the idle-typed
// session.status event alone.
func (i *Instance) clearStatus(sessionID string) {
	i.clearRunStatus(sessionID, 0)
}

func (i *Instance) clearRunStatus(sessionID string, runID uint64) {
	i.mu.Lock()
	if runID != 0 && i.runs[sessionID] != runID {
		i.mu.Unlock()
		return
	}
	delete(i.statuses, sessionID)
	i.mu.Unlock()
	i.Hub.Publish("session.status", map[string]any{"sessionID": sessionID, "status": StatusInfo{"type": "idle"}})
}

func (i *Instance) Statuses() map[string]StatusInfo {
	i.mu.Lock()
	defer i.mu.Unlock()
	out := map[string]StatusInfo{}
	for k, v := range i.statuses {
		out[k] = v
	}
	return out
}
