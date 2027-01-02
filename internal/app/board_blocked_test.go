package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Intellexie/intellexor/internal/board"
	"github.com/Intellexie/intellexor/internal/question"
	"github.com/Intellexie/intellexor/internal/session"
	"github.com/Intellexie/intellexor/internal/store"
	"github.com/Intellexie/intellexor/internal/util"
	"github.com/Intellexie/intellexor/internal/worktree"
)

// questionSSE emits one real question tool call, then finishes the turn after
// the answer arrives. Title generation gets an empty response so it does not
// consume a provider-call slot.
func questionSSE(calls *int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "title generator") {
			respondEmptyStop(w)
			return
		}
		fl, _ := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		if atomic.AddInt32(calls, 1) == 1 {
			chunk := map[string]any{"choices": []map[string]any{{
				"delta": map[string]any{"tool_calls": []map[string]any{{
					"index": 0, "id": "call_question", "type": "function",
					"function": map[string]any{"name": "question", "arguments": `{"questions":[{"question":"Which approach?","header":"Approach","options":[{"label":"A","description":"Option A"},{"label":"B","description":"Option B"}]}]}`},
				}}},
			}}}
			b, _ := json.Marshal(chunk)
			fmt.Fprintf(w, "data: %s\n\n", b)
			final := map[string]any{"choices": []map[string]any{{"delta": map[string]any{}, "finish_reason": "tool_calls"}}}
			b, _ = json.Marshal(final)
			fmt.Fprintf(w, "data: %s\n\n", b)
		} else {
			chunk := map[string]any{"choices": []map[string]any{{"delta": map[string]any{"content": "Continued."}}}}
			b, _ := json.Marshal(chunk)
			fmt.Fprintf(w, "data: %s\n\n", b)
			final := map[string]any{"choices": []map[string]any{{"delta": map[string]any{}, "finish_reason": "stop"}}}
			b, _ = json.Marshal(final)
			fmt.Fprintf(w, "data: %s\n\n", b)
		}
		fmt.Fprintf(w, "data: [DONE]\n\n")
		fl.Flush()
	}
}

func waitForCardColumn(t *testing.T, i *Instance, projectID, cardID, column string) board.Card {
	t.Helper()
	waitUntil(t, 5*time.Second, func() bool {
		c, ok := cardByID(t, i, projectID, cardID)
		return ok && c.Column == column
	})
	c, ok := cardByID(t, i, projectID, cardID)
	if !ok || c.Column != column {
		t.Fatalf("card column = %q, want %q", c.Column, column)
	}
	return c
}

// A real question tool call blocks an in-progress card; answering the final
// pending question immediately returns it to in-progress and lets the agent
// continue. Sessions without cards are unaffected.
func TestQuestionBlocksAndAnswerUnblocksCard(t *testing.T) {
	var calls int32
	i, s := setupAbortTest(t, questionSSE(&calls))
	projectID := store.ProjectID(i.Directory)
	card := linkCard(t, i, s, "Needs a decision", "inprogress")
	plain := &session.Session{ProjectID: projectID, Directory: i.Directory, Title: "plain"}
	if err := i.Mgr.Create(plain); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := i.Prompt(s, textInput("Choose an approach"))
		done <- err
	}()
	waitForCardColumn(t, i, projectID, card.ID, "blocked")
	pending := i.Quest.PendingFor(s.ID)
	if len(pending) != 1 {
		t.Fatalf("pending questions = %d, want 1", len(pending))
	}

	// Asking in an ordinary session does not create or move any card.
	plainDone := make(chan error, 1)
	go func() {
		_, err := i.Quest.Ask(context.Background(), plain.ID, []question.Q{{Question: "Plain?"}}, nil)
		plainDone <- err
	}()
	waitUntil(t, 5*time.Second, func() bool { return len(i.Quest.PendingFor(plain.ID)) == 1 })
	plainReq := i.Quest.PendingFor(plain.ID)[0]
	if err := i.Quest.Reply(plainReq.ID, [][]string{{"yes"}}); err != nil {
		t.Fatal(err)
	}
	if err := <-plainDone; err != nil {
		t.Fatal(err)
	}
	if c, _ := cardByID(t, i, projectID, card.ID); c.Column != "blocked" {
		t.Fatalf("ordinary session changed the card to %q", c.Column)
	}

	if err := i.Quest.Reply(pending[0].ID, [][]string{{"A"}}); err != nil {
		t.Fatal(err)
	}
	waitForCardColumn(t, i, projectID, card.ID, "inprogress")
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("agent did not continue after the answer")
	}
}

// Dismissing a question aborts the run but does not count as user input that
// resumes work. The card stays blocked until an explicit user prompt arrives;
// that prompt supersedes any still-pending question before taking the lock.
func TestDismissStaysBlockedAndExplicitPromptResumes(t *testing.T) {
	var calls int32
	i, s := setupAbortTest(t, questionSSE(&calls))
	projectID := store.ProjectID(i.Directory)
	card := linkCard(t, i, s, "Needs a decision", "inprogress")

	firstDone := make(chan error, 1)
	go func() {
		_, err := i.Prompt(s, textInput("Choose an approach"))
		firstDone <- err
	}()
	waitForCardColumn(t, i, projectID, card.ID, "blocked")
	req := i.Quest.PendingFor(s.ID)[0]
	if _, err := i.Quest.Reject(req.ID); err != nil {
		t.Fatal(err)
	}
	i.Abort(s.ID)
	select {
	case <-firstDone:
	case <-time.After(10 * time.Second):
		t.Fatal("dismissed run did not stop")
	}
	if c, _ := cardByID(t, i, projectID, card.ID); c.Column != "blocked" || c.Status != "waiting" {
		t.Fatalf("dismissed card = %+v, want blocked/waiting", c)
	}

	// A new explicit prompt is the user's unblock action. It must not queue
	// behind a pending question from the old turn.
	secondDone := make(chan error, 1)
	go func() {
		in := textInput("Use approach B instead")
		in.UserInput = true
		_, err := i.Prompt(s, in)
		secondDone <- err
	}()
	waitForCardColumn(t, i, projectID, card.ID, "inprogress")
	select {
	case <-secondDone:
	case <-time.After(10 * time.Second):
		t.Fatal("explicit prompt remained queued behind the old question")
	}
}

// A new explicit prompt while the old question is still pending supersedes
// that question and cancels the old run before waiting for the session lock.
func TestExplicitPromptSupersedesPendingQuestion(t *testing.T) {
	var calls int32
	i, s := setupAbortTest(t, questionSSE(&calls))
	sessionID := s.ID
	projectID := store.ProjectID(i.Directory)
	card := linkCard(t, i, s, "Needs a decision", "inprogress")

	firstDone := make(chan error, 1)
	go func() {
		_, err := i.Prompt(s, textInput("Choose an approach"))
		firstDone <- err
	}()
	waitForCardColumn(t, i, projectID, card.ID, "blocked")
	if len(i.Quest.PendingFor(sessionID)) != 1 {
		t.Fatal("old question is not pending")
	}

	secondDone := make(chan error, 1)
	go func() {
		in := textInput("Use approach B instead")
		in.UserInput = true
		_, err := i.Prompt(s, in)
		secondDone <- err
	}()
	waitForCardColumn(t, i, projectID, card.ID, "inprogress")
	if pending := i.Quest.PendingFor(sessionID); len(pending) != 0 {
		t.Fatalf("old question was not superseded: %+v", pending)
	}
	select {
	case <-firstDone:
	case <-time.After(10 * time.Second):
		t.Fatal("superseded run did not exit")
	}
	select {
	case err := <-secondDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("new prompt remained queued behind the old question")
	}
	if i.statusBusy(sessionID) {
		t.Fatal("old run cleanup left the completed new run busy")
	}
}

func TestExplicitPromptRejectsUntrackedQuestionWithoutSideEffects(t *testing.T) {
	i, s := setupAbortTest(t, textSSE("unused"))
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	runID := i.beginRun(s.ID, cancel)
	i.SetRunStatus(s.ID, runID, StatusInfo{"type": "busy"})
	askDone := make(chan error, 1)
	go func() {
		_, err := i.Quest.Ask(context.Background(), s.ID, []question.Q{{Question: "Keep?"}}, nil)
		askDone <- err
	}()
	waitUntil(t, 5*time.Second, func() bool { return len(i.Quest.PendingFor(s.ID)) == 1 })

	in := textInput("must not supersede")
	in.UserInput = true
	if _, err := i.Prompt(s, in); err == nil {
		t.Fatal("explicit prompt unexpectedly superseded an untracked question")
	}
	if pending := i.Quest.PendingFor(s.ID); len(pending) != 1 {
		t.Fatalf("rejected prompt changed questions: %+v", pending)
	}
	if !i.statusBusy(s.ID) {
		t.Fatal("rejected prompt aborted the current run")
	}
	req := i.Quest.PendingFor(s.ID)[0]
	if err := i.Quest.Reply(req.ID, [][]string{{"yes"}}); err != nil {
		t.Fatal(err)
	}
	if err := <-askDone; err != nil {
		t.Fatal(err)
	}
	i.SetRunStatus(s.ID, runID, StatusInfo{"type": "idle"})
}

// Done cards and archived sessions are lifecycle barriers: neither question
// activity nor explicit input may move them back to in-progress.
func TestAttentionDoesNotReactivateDoneOrArchivedCards(t *testing.T) {
	i, s := setupAbortTest(t, textSSE("ok"))
	projectID := store.ProjectID(i.Directory)
	card := linkCard(t, i, s, "Finished", "done")

	askDone := make(chan error, 1)
	go func() {
		_, err := i.Quest.Ask(context.Background(), s.ID, []question.Q{{Question: "Late?"}}, nil)
		askDone <- err
	}()
	waitUntil(t, 5*time.Second, func() bool { return len(i.Quest.PendingFor(s.ID)) == 1 })
	req := i.Quest.PendingFor(s.ID)[0]
	if err := i.Quest.Reply(req.ID, [][]string{{"late"}}); err != nil {
		t.Fatal(err)
	}
	if err := <-askDone; err != nil {
		t.Fatal(err)
	}
	if c, _ := cardByID(t, i, projectID, card.ID); c.Column != "done" {
		t.Fatalf("done card moved to %q", c.Column)
	}
	in := textInput("late explicit input")
	in.UserInput = true
	if _, err := i.Prompt(s, in); err != nil {
		t.Fatal(err)
	}
	if c, _ := cardByID(t, i, projectID, card.ID); c.Column != "done" {
		t.Fatalf("explicit input reactivated done card to %q", c.Column)
	}

	reviewCard := linkCard(t, i, s, "In review", "review")
	lateDone := make(chan error, 1)
	go func() {
		_, err := i.Quest.Ask(context.Background(), s.ID, []question.Q{{Question: "Review?"}}, nil)
		lateDone <- err
	}()
	waitUntil(t, 5*time.Second, func() bool { return len(i.Quest.PendingFor(s.ID)) == 1 })
	reviewReq := i.Quest.PendingFor(s.ID)[0]
	if err := i.Quest.Reply(reviewReq.ID, [][]string{{"late"}}); err != nil {
		t.Fatal(err)
	}
	if err := <-lateDone; err != nil {
		t.Fatal(err)
	}
	if c, _ := cardByID(t, i, projectID, reviewCard.ID); c.Column != "review" {
		t.Fatalf("review card moved to %q", c.Column)
	}

	archivedCard := linkCard(t, i, s, "Archived", "blocked")
	now := time.Now().UnixMilli()
	s.Time.Archived = &now
	if err := i.Mgr.Save(s); err != nil {
		t.Fatal(err)
	}
	resumeBlockedCard(i, s.ID)
	if c, _ := cardByID(t, i, projectID, archivedCard.ID); c.Column != "blocked" {
		t.Fatalf("archived card moved to %q", c.Column)
	}
	in = textInput("late archived input")
	in.UserInput = true
	if _, err := i.Prompt(s, in); err != nil {
		t.Fatal(err)
	}
	if c, _ := cardByID(t, i, projectID, archivedCard.ID); c.Column != "blocked" {
		t.Fatalf("explicit input reactivated archived card to %q", c.Column)
	}
}

// Answering one of several pending questions must not clear the attention
// state early. Only the final actual answer returns the card to in-progress.
func TestOverlappingQuestionsStayBlockedUntilFinalAnswer(t *testing.T) {
	i, s := setupAbortTest(t, textSSE("unused"))
	projectID := store.ProjectID(i.Directory)
	card := linkCard(t, i, s, "Two questions", "inprogress")

	firstDone := make(chan error, 1)
	secondDone := make(chan error, 1)
	var firstID, secondID string
	go func() {
		_, err := i.Quest.Ask(context.Background(), s.ID, []question.Q{{Question: "First?"}}, nil)
		firstDone <- err
	}()
	waitUntil(t, 5*time.Second, func() bool { return len(i.Quest.PendingFor(s.ID)) == 1 })
	firstID = i.Quest.PendingFor(s.ID)[0].ID
	go func() {
		_, err := i.Quest.Ask(context.Background(), s.ID, []question.Q{{Question: "Second?"}}, nil)
		secondDone <- err
	}()
	waitUntil(t, 5*time.Second, func() bool { return len(i.Quest.PendingFor(s.ID)) == 2 })
	for _, req := range i.Quest.PendingFor(s.ID) {
		if req.ID != firstID {
			secondID = req.ID
		}
	}
	waitForCardColumn(t, i, projectID, card.ID, "blocked")

	if err := i.Quest.Reply(firstID, [][]string{{"one"}}); err != nil {
		t.Fatal(err)
	}
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
	if c, _ := cardByID(t, i, projectID, card.ID); c.Column != "blocked" {
		t.Fatalf("card unblocked with one question remaining: %q", c.Column)
	}
	if err := i.Quest.Reply(secondID, [][]string{{"two"}}); err != nil {
		t.Fatal(err)
	}
	if err := <-secondDone; err != nil {
		t.Fatal(err)
	}
	waitForCardColumn(t, i, projectID, card.ID, "inprogress")
}

// Aborting a pending question is cancellation, not an answer. The card stays
// blocked with its attention status until the user explicitly resumes it.
func TestAbortKeepsCardBlocked(t *testing.T) {
	i, s := setupAbortTest(t, textSSE("unused"))
	projectID := store.ProjectID(i.Directory)
	card := linkCard(t, i, s, "Abort me", "inprogress")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := i.Quest.Ask(ctx, s.ID, []question.Q{{Question: "Wait?"}}, nil)
		done <- err
	}()
	waitForCardColumn(t, i, projectID, card.ID, "blocked")
	cancel()
	if err := <-done; err == nil {
		t.Fatal("cancelled question returned no error")
	}
	i.SetStatus(s.ID, StatusInfo{"type": "idle"})
	c, _ := cardByID(t, i, projectID, card.ID)
	if c.Column != "blocked" || c.Status != "waiting" {
		t.Fatalf("aborted card = %+v, want blocked/waiting", c)
	}
}

// Automated prompts do not unblock a card. Only PromptInput.UserInput marks
// an explicit user action; alarms/watchers/card starts leave it false.
func TestAutomatedPromptDoesNotUnblockCard(t *testing.T) {
	i, s := setupAbortTest(t, textSSE("automatic"))
	projectID := store.ProjectID(i.Directory)
	card := linkCard(t, i, s, "Waiting", "blocked")
	if _, _, err := board.SetRuntime(projectID, card.ID, board.Runtime{Status: "waiting", StatusText: "waiting for user input"}); err != nil {
		t.Fatal(err)
	}
	if _, err := i.Prompt(s, textInput("alarm-triggered")); err != nil {
		t.Fatal(err)
	}
	c, _ := cardByID(t, i, projectID, card.ID)
	if c.Column != "blocked" || c.Status != "waiting" {
		t.Fatalf("automated prompt changed card = %+v", c)
	}
}

// Archiving releases a pending question and recovers the blocked card without
// allowing the aborted run's late events to reactivate it.
func TestArchivePendingQuestionRecoversBlockedCard(t *testing.T) {
	var calls int32
	i, s := setupAbortTest(t, questionSSE(&calls))
	sessionID := s.ID
	projectID := store.ProjectID(i.Directory)
	card := linkCard(t, i, s, "Archive while waiting", "inprogress")
	runDone := make(chan error, 1)
	go func() {
		_, err := i.Prompt(s, textInput("Choose"))
		runDone <- err
	}()
	waitForCardColumn(t, i, projectID, card.ID, "blocked")
	if len(i.Quest.PendingFor(sessionID)) != 1 {
		t.Fatal("question is not pending")
	}
	if _, err := i.ArchiveSession(s, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := board.RecoverArchivedSession(projectID, sessionID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-runDone:
	case <-time.After(10 * time.Second):
		t.Fatal("archived run did not exit")
	}
	if pending := i.Quest.PendingFor(sessionID); len(pending) != 0 {
		t.Fatalf("archive left questions pending: %+v", pending)
	}
	// A stale reply and a late callback cannot reactivate the recovered card.
	if err := i.Quest.Reply("que_stale", [][]string{{"A"}}); err == nil {
		t.Fatal("stale question reply unexpectedly succeeded")
	}
	reconcileCardAttention(i, sessionID, false)
	c, _ := cardByID(t, i, projectID, card.ID)
	if c.Column != "open" || c.SessionID != sessionID || c.Status != "" {
		t.Fatalf("archived card = %+v, want open with historical link", c)
	}
	fresh, err := i.Mgr.Find(sessionID)
	if err != nil || !sessionArchived(fresh) {
		t.Fatalf("archived flag was overwritten: session=%+v err=%v", fresh, err)
	}
	in := textInput("must not resume")
	in.UserInput = true
	if _, err := i.Prompt(s, in); err != nil {
		t.Fatal(err)
	}
	if c, _ := cardByID(t, i, projectID, card.ID); c.Column != "open" {
		t.Fatalf("late interaction moved archived card to %q", c.Column)
	}
	if _, err := i.ArchiveSession(s, 0); err != nil {
		t.Fatal(err)
	}
	if c, _ := cardByID(t, i, projectID, card.ID); c.Column != "open" {
		t.Fatalf("restoring archived session moved card to %q", c.Column)
	}
}

// Deleting a session with a pending question releases the run before detaching
// the card, so no late question callback can move the recovered card again.
func TestDeletePendingQuestionRecoversBlockedCard(t *testing.T) {
	var calls int32
	i, s := setupAbortTest(t, questionSSE(&calls))
	sessionID := s.ID
	projectID := store.ProjectID(i.Directory)
	card := linkCard(t, i, s, "Delete while waiting", "inprogress")
	runDone := make(chan error, 1)
	go func() {
		_, err := i.Prompt(s, textInput("Choose"))
		runDone <- err
	}()
	waitForCardColumn(t, i, projectID, card.ID, "blocked")
	if err := i.DeleteSession(s); err != nil {
		t.Fatal(err)
	}
	if _, err := board.DetachSession(projectID, sessionID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-runDone:
	case <-time.After(10 * time.Second):
		t.Fatal("deleted run did not exit")
	}
	if _, err := i.Mgr.Find(sessionID); err == nil {
		t.Fatal("deleted session was recreated by its aborted run")
	}
	c, _ := cardByID(t, i, projectID, card.ID)
	if c.Column != "open" || c.SessionID != "" || c.Status != "" {
		t.Fatalf("deleted card = %+v, want clean open card", c)
	}
}

// Archived sessions are lifecycle barriers for runtime snapshots as well as
// column transitions: late status and usage events must not mutate the card.
func TestArchivedSessionIgnoresCardRuntimeUpdates(t *testing.T) {
	i, s := setupAbortTest(t, textSSE("unused"))
	projectID := store.ProjectID(i.Directory)
	card := linkCard(t, i, s, "Archived runtime", "inprogress")
	if _, _, err := board.SetRuntime(projectID, card.ID, board.Runtime{
		Status: "running", StatusText: "before archive", StartedAt: 123, Cost: 4, Tokens: 5,
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	s.Time.Archived = &now
	s.Cost = 99
	total := 100.0
	s.Tokens.Total = &total
	if err := i.Mgr.Save(s); err != nil {
		t.Fatal(err)
	}

	i.SetStatus(s.ID, StatusInfo{"type": "busy"})
	refreshCardRuntime(i, s.ID, 0)
	c, _ := cardByID(t, i, projectID, card.ID)
	if c.Column != "inprogress" || c.Status != "running" || c.StatusText != "before archive" ||
		c.StartedAt != 123 || c.Cost != 4 || c.Tokens != 5 {
		t.Fatalf("archived session changed card runtime: %+v", c)
	}
}

// Provider failure runtime status remains distinct from the blocked column and
// is not erased by the idle status emitted when the failed run exits.
func TestProviderFailureStatusSurvivesBlockedColumnIdle(t *testing.T) {
	i, s := setupAbortTest(t, textSSE("unused"))
	projectID := store.ProjectID(i.Directory)
	card := linkCard(t, i, s, "Failed while waiting", "blocked")
	markCardBlocked(i, s.ID, "bad provider request")
	i.SetStatus(s.ID, StatusInfo{"type": "idle"})
	c, _ := cardByID(t, i, projectID, card.ID)
	if c.Column != "blocked" || c.Status != "blocked" || c.StatusText != "bad provider request" {
		t.Fatalf("provider failure was overwritten: %+v", c)
	}
}

// An invalid retry is read-only: it must not dismiss a pending question or
// abort the run while reporting the stale message ID.
func TestInvalidRetryDoesNotSupersedeQuestion(t *testing.T) {
	i, s := setupAbortTest(t, textSSE("unused"))
	askDone := make(chan error, 1)
	go func() {
		_, err := i.Quest.Ask(context.Background(), s.ID, []question.Q{{Question: "Keep?"}}, nil)
		askDone <- err
	}()
	waitUntil(t, 5*time.Second, func() bool { return len(i.Quest.PendingFor(s.ID)) == 1 })
	if _, err := i.Retry(s, "msg_stale"); err == nil {
		t.Fatal("stale retry unexpectedly succeeded")
	}
	if pending := i.Quest.PendingFor(s.ID); len(pending) != 1 {
		t.Fatalf("invalid retry dismissed question: %+v", pending)
	}
	req := i.Quest.PendingFor(s.ID)[0]
	if err := i.Quest.Reply(req.ID, [][]string{{"yes"}}); err != nil {
		t.Fatal(err)
	}
	if err := <-askDone; err != nil {
		t.Fatal(err)
	}
}

func TestRetryPreflightOnlySupersedesCurrentQuestionRun(t *testing.T) {
	i, s := setupAbortTest(t, textSSE("unused"))
	user := session.UserMessage{ID: "msg_1000000000000AAAAAA", SessionID: s.ID, Role: "user", Agent: "build"}
	if err := i.Mgr.SaveMessage(s, user); err != nil {
		t.Fatal(err)
	}
	failed := session.AssistantMessage{
		ID: "msg_1000000000001BBBBBB", SessionID: s.ID, Role: "assistant", ParentID: user.ID,
		Error: session.NewNamedError("APIError", map[string]any{"message": "failed"}),
	}
	if err := i.Mgr.SaveMessage(s, failed); err != nil {
		t.Fatal(err)
	}

	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	runID := i.beginRun(s.ID, cancel)
	i.SetRunStatus(s.ID, runID, StatusInfo{"type": "busy"})
	askDone := make(chan error, 1)
	go func() {
		_, err := i.Quest.AskRun(context.Background(), s.ID, runID, []question.Q{{Question: "Current?"}}, nil)
		askDone <- err
	}()
	waitUntil(t, 5*time.Second, func() bool { return len(i.Quest.PendingFor(s.ID)) == 1 })
	superseded, _, _, err := i.validateRetry(s, failed.ID)
	if err != nil || superseded != runID {
		t.Fatalf("current question run preflight = %d, %v; want %d", superseded, err, runID)
	}
	if !i.supersedeQuestionRun(s.ID, runID) {
		t.Fatal("current question run was not superseded")
	}
	if err := <-askDone; err == nil {
		t.Fatal("superseded question returned no error")
	}
	i.SetRunStatus(s.ID, runID, StatusInfo{"type": "idle"})

	for _, tc := range []struct {
		name   string
		askRun uint64
	}{
		{name: "untracked question", askRun: 0},
		{name: "stale question run", askRun: runID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, cancel := context.WithCancel(context.Background())
			defer cancel()
			current := i.beginRun(s.ID, cancel)
			i.SetRunStatus(s.ID, current, StatusInfo{"type": "busy"})
			done := make(chan error, 1)
			go func() {
				_, err := i.Quest.AskRun(context.Background(), s.ID, tc.askRun, []question.Q{{Question: "Keep?"}}, nil)
				done <- err
			}()
			waitUntil(t, 5*time.Second, func() bool { return len(i.Quest.PendingFor(s.ID)) == 1 })
			if superseded, _, _, err := i.validateRetry(s, failed.ID); err == nil || superseded != 0 {
				t.Fatalf("unsafe preflight = %d, %v; want rejection", superseded, err)
			}
			if pending := i.Quest.PendingFor(s.ID); len(pending) != 1 {
				t.Fatalf("rejected preflight changed questions: %+v", pending)
			}
			req := i.Quest.PendingFor(s.ID)[0]
			if err := i.Quest.Reply(req.ID, [][]string{{"yes"}}); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			i.SetRunStatus(s.ID, current, StatusInfo{"type": "idle"})
		})
	}
}

func TestRetryReloadsAbortedQuestionAttempt(t *testing.T) {
	i, s := setupAbortTest(t, textSSE("recovered"))
	user := session.UserMessage{ID: util.ID("msg"), SessionID: s.ID, Role: "user", Agent: "build"}
	if err := i.Mgr.SaveMessage(s, user); err != nil {
		t.Fatal(err)
	}
	if err := i.Mgr.SavePart(s, session.Part{ID: util.ID("prt"), SessionID: s.ID, MessageID: user.ID, Type: "text", Text: "original"}); err != nil {
		t.Fatal(err)
	}
	failed := session.AssistantMessage{
		ID: util.ID("msg"), SessionID: s.ID, Role: "assistant", ParentID: user.ID,
		Error: session.NewNamedError("APIError", map[string]any{"message": "failed"}),
	}
	if err := i.Mgr.SaveMessage(s, failed); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runID := i.beginRun(s.ID, cancel)
	i.SetRunStatus(s.ID, runID, StatusInfo{"type": "busy"})
	askDone := make(chan error, 1)
	oldSession := *s
	sessionID := s.ID
	go func() {
		_, err := i.Quest.AskRun(ctx, sessionID, runID, []question.Q{{Question: "Current?"}}, nil)
		// Model the old run's unwind: cancellation rewrites the same latest
		// attempt as aborted before the retry acquires the session lock.
		failed.Error = session.NewNamedError("MessageAbortedError", map[string]any{"message": "Message aborted"})
		_ = i.Mgr.SaveMessage(&oldSession, failed)
		i.SetRunStatus(sessionID, runID, StatusInfo{"type": "idle"})
		askDone <- err
	}()
	waitUntil(t, 5*time.Second, func() bool { return len(i.Quest.PendingFor(s.ID)) == 1 })

	wp, err := i.Retry(s, failed.ID)
	if err != nil {
		t.Fatalf("retry rejected the superseded question attempt: %v", err)
	}
	if a := wp.Info.(session.AssistantMessage); a.Error != nil || a.ParentID != user.ID {
		t.Fatalf("retry did not recover the original turn: %+v", a)
	}
	msgs, err := i.Mgr.LoadMessages(s)
	if err != nil {
		t.Fatal(err)
	}
	if got := userTexts(msgs); len(got) != 1 || got[0] != "original" {
		t.Fatalf("retry duplicated or changed the user turn: %v", got)
	}
	if err := <-askDone; err == nil {
		t.Fatal("superseded question returned no error")
	}
}

func initBlockedTestRepo(t *testing.T, dir string) {
	t.Helper()
	for _, args := range [][]string{{"init", "-q"}, {"config", "user.email", "test@example.com"}, {"config", "user.name", "Test"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "tracked.txt"}, {"commit", "-qm", "base"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
}

// An isolated card runs on its parent instance even when a second instance is
// registered for the worktree. Ownership survives idle, and stop-with-unlink
// aborts the parent's live run rather than silently targeting the worktree.
func TestIsolatedWorktreeSessionOwnershipAndStop(t *testing.T) {
	var calls int32
	parent, _ := setupAbortTest(t, questionSSE(&calls))
	initBlockedTestRepo(t, parent.Directory)
	projectID := store.ProjectID(parent.Directory)
	card, err := board.Add(projectID, "Isolated question", board.AddOpts{Isolate: true})
	if err != nil {
		t.Fatal(err)
	}
	sessionID, err := startCard(parent, projectID, card.ID)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := parent.Mgr.Find(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if sess.Worktree == nil {
		t.Fatal("card did not create an isolated worktree")
	}
	t.Cleanup(func() {
		_ = worktree.Remove(parent.Directory, worktree.Info{Branch: sess.Worktree.Branch, Path: sess.Worktree.Path})
	})
	waitForCardColumn(t, parent, projectID, card.ID, "blocked")
	worktreeInstance := New(sess.Directory)
	waitInstanceIdle(t, worktreeInstance)
	if got := InstanceForSession(sessionID, sess.Directory); got != parent {
		t.Fatalf("pending question owner = %p, want parent %p (worktree %p)", got, parent, worktreeInstance)
	}
	req := parent.Quest.PendingFor(sessionID)[0]
	if err := parent.Quest.Reply(req.ID, [][]string{{"A"}}); err != nil {
		t.Fatal(err)
	}
	waitForCardColumn(t, parent, projectID, card.ID, "inprogress")
	waitUntil(t, 10*time.Second, func() bool { return !parent.statusBusy(sessionID) })
	if got := InstanceForSession(sessionID, sess.Directory); got != parent {
		t.Fatalf("idle owner = %p, want parent %p (worktree %p)", got, parent, worktreeInstance)
	}

	// Start another isolated run and stop it through the board hook while the
	// worktree instance exists. Reset only the fake provider's call counter so
	// its first call for this run emits a real question tool call.
	atomic.StoreInt32(&calls, 0)
	secondCard, err := board.Add(projectID, "Isolated stop", board.AddOpts{Isolate: true})
	if err != nil {
		t.Fatal(err)
	}
	secondID, err := startCard(parent, projectID, secondCard.ID)
	if err != nil {
		t.Fatal(err)
	}
	waitForCardColumn(t, parent, projectID, secondCard.ID, "blocked")
	open := "open"
	empty := ""
	if _, err := board.Update(projectID, secondCard.ID, nil, &open, nil, &empty); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 10*time.Second, func() bool { return !parent.statusBusy(secondID) })
	if parent.statusBusy(secondID) {
		t.Fatal("stop did not abort the parent-owned isolated run")
	}
	if worktreeInstance.statusBusy(secondID) {
		t.Fatal("stop incorrectly ran on the worktree instance")
	}
}
