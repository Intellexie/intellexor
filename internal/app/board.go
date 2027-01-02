package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/Intellexie/intellexor/internal/board"
	"github.com/Intellexie/intellexor/internal/config"
	"github.com/Intellexie/intellexor/internal/session"
	"github.com/Intellexie/intellexor/internal/store"
	"github.com/Intellexie/intellexor/internal/util"
	"github.com/Intellexie/intellexor/internal/worktree"
)

// Agent-side board integration: watching cards (pinged when they are marked
// done) and starting cards (the web UI's Start button, triggered by the
// agent). Both are exposed through the board tool; this file holds the
// orchestration that needs instance-level access.

// Every instance registers itself so a board mutation made through one of
// them (agent tool call, HTTP route, ACP) can reach the sessions of the same
// project. The first registration also wires the board package's done-hook;
// board.Update is the single choke point for all move entry points.
var (
	instMu   sync.Mutex
	instReg  []*Instance
	hookOnce sync.Once
	// doneHookWork is indirect so tests can wait for the asynchronous dependency
	// pass without changing its production scheduling behavior.
	doneHookWork = triggerReadyCards
)

func registerInstance(i *Instance) {
	hookOnce.Do(func() {
		board.OnMovedToDone = onCardDone
		board.OnStopped = onCardStopped
		startScheduler()
		startCronScheduler()
		startAlarmScheduler()
	})
	instMu.Lock()
	instReg = append(instReg, i)
	instMu.Unlock()
}

// onCardStopped aborts the agent session released by a card that was moved
// back to a waiting column. The cancel func lives on the instance that ran
// the prompt loop, which may be the parent of an isolated worktree.
func onCardStopped(projectID, sessionID string) {
	in := InstanceForSession(sessionID, "")
	if in == nil {
		in = instanceForProject(projectID)
	}
	if in != nil {
		in.Abort(sessionID)
	}
}

func instanceForProject(projectID string) *Instance {
	instMu.Lock()
	defer instMu.Unlock()
	for _, i := range instReg {
		if store.ProjectID(i.Directory) == projectID {
			return i
		}
	}
	return nil
}

func instanceForDirectory(dir string) *Instance {
	instMu.Lock()
	defer instMu.Unlock()
	for _, i := range instReg {
		if i.Directory == dir {
			return i
		}
	}
	return nil
}

// InstanceForSession returns the registered runtime that owns sessionID's
// live state. An isolated card starts through its parent instance but its
// session directory is the worktree, so directory lookup alone can select a
// second instance with different locks, cancellation and question services.
// A pending question identifies its service directly; otherwise the instance
// that registered the latest run remains the owner even after going idle.
// directory is only a fallback for sessions that have never run here.
func InstanceForSession(sessionID, directory string) *Instance {
	instMu.Lock()
	instances := append([]*Instance(nil), instReg...)
	instMu.Unlock()
	var sess *session.Session
	for _, i := range instances {
		if s, err := i.Mgr.Find(sessionID); err == nil {
			sess = s
			break
		}
	}
	if sess == nil {
		return nil
	}
	var project, preferred *Instance
	for _, i := range instances {
		sameProject := store.ProjectID(i.Directory) == sess.ProjectID
		sameDirectory := i.Directory == directory || i.Directory == sess.Directory
		if !sameProject && !sameDirectory {
			continue
		}
		if project == nil && sameProject {
			project = i
		}
		if preferred == nil && sameDirectory {
			preferred = i
		}
		if len(i.Quest.PendingFor(sessionID)) > 0 || i.OwnsSession(sessionID) {
			return i
		}
	}
	if preferred != nil {
		return preferred
	}
	return project
}

// onCardDone fires when a card lands in the done column (from any entry
// point — agent tool, HTTP API, ACP): watchers are pinged, and every open
// card whose blockers are now all done is started automatically (the
// dependency flow; the legacy single link is a one-element blockedBy). The
// auto-start is the same flow as the web UI's Start button and only applies
// while the target is still waiting in open — if it was picked up meanwhile,
// it is skipped like any other not-ready card.
func onCardDone(projectID string, card board.Card) {
	notifyWatchers(projectID, card)
	in := instanceForProject(projectID)
	if in == nil {
		return
	}
	go runDoneHook(in, projectID)
}

func runDoneHook(in *Instance, projectID string) {
	instMu.Lock()
	work := doneHookWork
	instMu.Unlock()
	work(in, projectID)
}

// triggerReadyCards starts every open, unowned card whose blockers are all
// done — the dependency chain: finishing one card releases the next wave.
// Only explicitly linked cards start: a card with no blockers is not part
// of the chain and waits for a manual start (the empty-BlockedBy fallthrough
// of blockersSatisfied must not read as "ready"). The project's max_running
// cap (config board.max_running) limits how many cards run at once; cards
// already in inprogress or blocked count against it because both own an
// active session. Manual starts are never capped.
// Missing blocker IDs count as satisfied (a deleted blocker must not block
// forever — Delete clears references anyway).
func triggerReadyCards(in *Instance, projectID string) {
	maxRun := config.Merge(in.Directory).Board.MaxRunningOrZero()
	for {
		cards, err := board.Get(projectID)
		if err != nil {
			return
		}
		done := map[string]bool{}
		running := 0
		for _, c := range cards {
			if c.Column == "done" {
				done[c.ID] = true
			}
			if (c.Column == "inprogress" || c.Column == "blocked") && c.SessionID != "" {
				running++
			}
		}
		if maxRun > 0 && running >= maxRun {
			return
		}
		started := false
		for _, c := range cards {
			// a waiting card's session link (if any) is historical — the
			// agent was aborted when the card was moved back — so the card
			// is startable; startCard replaces the link
			if !board.IsWaiting(c.Column) || len(c.BlockedBy) == 0 || !blockersSatisfied(c, done) {
				continue
			}
			if _, err := startCard(in, projectID, c.ID); err != nil {
				// best effort: the card stays in open for a manual start
				continue
			}
			started = true
			break // re-evaluate cap and readiness from a fresh board load
		}
		if !started {
			return
		}
	}
}

// blockersSatisfied reports whether every blocker of the card is done.
// Blockers that no longer exist count as satisfied.
func blockersSatisfied(c board.Card, done map[string]bool) bool {
	for _, b := range c.BlockedBy {
		if !done[b] {
			return false
		}
	}
	return true
}

// notifyWatchers prompts every session watching the card with a short
// message on behalf of the user. Called after the board lock is released;
// each prompt runs asynchronously so the mover is never blocked — a busy
// watcher simply receives the message once its current turn finishes.
func notifyWatchers(projectID string, card board.Card) {
	in := instanceForProject(projectID)
	if in == nil {
		return
	}
	for _, sid := range card.Watchers {
		// session files are keyed by project, so any instance of the project
		// can load the watcher — not just the one in its own directory
		sess, err := in.Mgr.Find(sid)
		if err != nil {
			continue
		}
		target := InstanceForSession(sess.ID, sess.Directory)
		if target == nil {
			target = in
		}
		go promptWatcher(target, sess, card)
	}
}

func promptWatcher(i *Instance, s *session.Session, card board.Card) {
	msg := fmt.Sprintf("Card %q (id: %s) has been marked done.", card.Title, card.ID)
	if s.Agent == "orchestrator" {
		// the orchestrator coordinates by ticket ID and started the card
		// itself, so the short default message is all it needs to react
		msg = fmt.Sprintf("Ticket %s is done.", card.ID)
	}
	raw, _ := json.Marshal(map[string]any{"type": "text", "text": msg})
	in := PromptInput{Parts: []json.RawMessage{raw}}
	// run on the model the user last picked in the session's composer, same
	// as alarm wake-ups — not the model the session was created with
	if sel, variant := lastComposerModel(i, s); sel != nil {
		in.Model = sel
		in.Variant = variant
	}
	_, _ = i.Prompt(s, in)
}

// errCardNotOpen is returned by startCard when the card is no longer waiting
// in open (already started, moved, or deleted) — the scheduler uses it to
// tell a stale schedule apart from a transient failure.
var errCardNotOpen = errors.New("card is not waiting in the open column")

// ErrCardNotOpen is the exported form of the start precondition failure:
// the card is not waiting in a waiting column (already started, moved or
// deleted). The HTTP start route maps it to a distinct error name.
var ErrCardNotOpen = errCardNotOpen

// StartCard starts a new agent session on a waiting card — the one shared
// start path behind every entry point (web UI Start button, board tool,
// done-link trigger, scheduler), so a card is always prompted with its full
// task: title, description, acceptance criteria and attachments. Returns
// the new session ID.
func StartCard(i *Instance, projectID, cardID string) (string, error) {
	return startCard(i, projectID, cardID)
}

// startCard starts a new agent session on a card — the same flow as the web
// UI's Start button: create the session, link the card to it and move it to
// inprogress BEFORE prompting (so the agent knows its card from the first
// step), then prompt it with the card's title as its task. The task title
// goes in as the plain user message; all card handling guidance is injected
// server-side into the system prompt (boardContext). Returns the new
// session ID.
//
// The card must still be waiting (planning or open); a session link it
// still carries — a run moved back, or a stale link to a deleted session —
// is replaced by the fresh one. Every caller (Start button, board tool,
// done-link trigger, scheduler) checks that beforehand, and the re-check
// here closes the race where a card is started twice by two paths at
// nearly the same time.
func startCard(i *Instance, projectID, cardID string) (string, error) {
	cards, err := board.Get(projectID)
	if err != nil {
		return "", err
	}
	var card *board.Card
	for idx := range cards {
		if cards[idx].ID == cardID {
			card = &cards[idx]
			break
		}
	}
	if card == nil {
		return "", fmt.Errorf("card not found: %s", cardID)
	}
	if !board.IsWaiting(card.Column) {
		return "", errCardNotOpen
	}
	// The card may still carry a session link — a previous run that was
	// moved back to a waiting column, or a stale link to a session that has
	// since been deleted. Starting always means a fresh session: abort the
	// linked one if it still exists (it is usually already stopped by the
	// move-back) and replace the link with the new session below.
	if card.SessionID != "" {
		if old, err := i.Mgr.Find(card.SessionID); err == nil {
			target := InstanceForSession(old.ID, old.Directory)
			if target == nil {
				target = i
			}
			target.Abort(old.ID)
		}
	}
	// the card picks its agent and model, falling back to the defaults:
	// agent "" runs the build agent; model "" (or an unparseable value)
	// pins the global last-selected model — what the user last picked in
	// any composer — or, with nothing recorded yet, the UI-equivalent
	// default (first connected provider with its preferred model), so a
	// scheduled, tool-driven or dependency start lands on the model the
	// user actually uses, never on whatever the prompt-time fallbacks
	// (config model, pickDefault) would scrape together. Thinking effort is
	// independent: only the card's explicit variant (including one inherited
	// from its creating session) applies; the global composer's variant does
	// not leak into standalone cards. With nothing connected, stay unpinned
	// and let the prompt resolve (and error) as usual.
	agentName := card.Agent
	if agentName == "" {
		agentName = "build"
	}
	sel := cardModelSel(card.Model)
	selVariant := card.Variant
	if strings.EqualFold(strings.TrimSpace(selVariant), "default") || strings.EqualFold(strings.TrimSpace(selVariant), "normal") {
		selVariant = ""
	}
	if sel == nil {
		sel, _ = defaultModelSel(i.Directory)
	}
	sess := &session.Session{
		ProjectID: projectID,
		Directory: i.Directory,
		Title:     card.Title,
		Agent:     agentName,
	}
	// worktree isolation: when the card opts in (or the config default is
	// on), the session runs in a fresh worktree on its own branch — before
	// the session is created, so the very first prompt already works there
	started := false
	defer func() {
		// if the start fails after the worktree was created, do not leave
		// the branch and directory behind
		if !started && sess.Worktree != nil {
			_ = worktree.Remove(i.Directory, worktree.Info{
				Branch: sess.Worktree.Branch, Path: sess.Worktree.Path,
			})
		}
	}()
	if isolationWanted(i, card) {
		wt, werr := worktree.Create(i.Directory, "card-"+card.ID, worktree.ConfigOf(i.Directory))
		if werr != nil {
			return "", fmt.Errorf("worktree isolation failed: %w", werr)
		}
		sess.Directory = wt.Path
		sess.Worktree = &session.WorktreeInfo{Branch: wt.Branch, Path: wt.Path, Base: wt.Base}
	}
	if sel != nil {
		sess.Model = &session.ModelRef{ID: sel.ModelID, ProviderID: sel.ProviderID, Variant: selVariant}
	}
	if err := i.Mgr.Create(sess); err != nil {
		return "", err
	}
	if sess.Worktree != nil {
		if _, err := board.SetWorktree(projectID, cardID, sess.Worktree.Branch, sess.Worktree.Path); err == nil {
			card.Branch, card.WorktreePath = sess.Worktree.Branch, sess.Worktree.Path
		}
	}
	i.Hub.Publish("session.created", map[string]any{"sessionID": sess.ID, "info": *sess})
	i.Hub.Publish("session.updated", map[string]any{"sessionID": sess.ID, "info": *sess})
	col := "inprogress"
	if _, err := board.Update(projectID, cardID, nil, &col, nil, &sess.ID); err != nil {
		return "", err
	}
	// Update clears the card's start schedule as it leaves open: a schedule
	// is consumed by the start, so moving the card back to open later cannot
	// fire a stale start time
	// same broadcast the board HTTP routes and tool send: connected web
	// clients refresh the board and give the new session a tab (the
	// Start-button flow) even though no client initiated this start
	i.Hub.Publish("board.updated", map[string]any{"directory": i.Directory})
	// the card's task is the plain user message — title plus, when set, its
	// description and acceptance criteria; its attachments (if any) ride
	// along as file parts — the same shape the composer sends
	raw, _ := json.Marshal(map[string]any{"type": "text", "text": cardTaskText(*card)})
	parts := []json.RawMessage{raw}
	for _, a := range card.Attachments {
		b, err := json.Marshal(a)
		if err != nil {
			continue
		}
		parts = append(parts, b)
	}
	// Publish the initial runtime before launching the prompt. A fast turn can
	// finish before this function returns; writing "running" afterwards would
	// overwrite the idle sync and leave the card spinner stuck. The write is
	// scoped to this session and the active column so a concurrent move or
	// re-link cannot be overwritten either.
	startedAt := util.Now()
	if _, changed, err := board.SetSessionRuntime(projectID, sess.ID, []string{"inprogress", "blocked"}, board.Runtime{
		Status:    "running",
		StartedAt: startedAt,
	}); err == nil && changed {
		i.Hub.Publish("board.updated", map[string]any{"directory": i.Directory})
	}
	// The prompt refreshes its session after taking the run lock. Give the
	// background run its own copy so startCard can still read sess.ID and the
	// deferred worktree cleanup without racing that refresh.
	promptSession := *sess
	go func() {
		_, _ = i.Prompt(&promptSession, PromptInput{Agent: agentName, Model: sel, Variant: selVariant, Parts: parts})
	}()
	started = true
	return sess.ID, nil
}

// cardTaskText builds the prompt the card's session is started with: the
// title, plus — when set — the description and the acceptance criteria, so
// the agent works against the full spec and not just the title.
func cardTaskText(c board.Card) string {
	var b strings.Builder
	b.WriteString(c.Title)
	if d := strings.TrimSpace(c.Description); d != "" {
		b.WriteString("\n\nDescription: " + d)
	}
	if cr := strings.TrimSpace(c.Criteria); cr != "" {
		b.WriteString("\n\nAcceptance criteria:\n" + cr)
	}
	return b.String()
}

// cardModelSel parses a card's model field ("provider/model") into a
// selection; "" or a malformed value yields nil (use the default).
func cardModelSel(model string) *ModelSel {
	if model == "" {
		return nil
	}
	p, m, ok := strings.Cut(model, "/")
	if !ok || p == "" || m == "" {
		return nil
	}
	return &ModelSel{ProviderID: p, ModelID: m}
}
