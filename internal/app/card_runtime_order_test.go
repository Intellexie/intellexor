package app

import (
	"context"
	"testing"

	"github.com/Intellexie/intellexor/internal/board"
	"github.com/Intellexie/intellexor/internal/store"
)

// A usage refresh after the idle status event must not resurrect the card's
// running state. Status events own running/idle; refreshes only carry usage.
func TestUsageRefreshAfterIdleDoesNotRestoreRunning(t *testing.T) {
	i, s := setupAbortTest(t, textSSE("unused"))
	projectID := store.ProjectID(i.Directory)
	card := linkCard(t, i, s, "Runtime ordering", "inprogress")
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	runID := i.beginRun(s.ID, cancel)
	i.SetRunStatus(s.ID, runID, StatusInfo{"type": "busy"})
	i.SetRunStatus(s.ID, runID, StatusInfo{"type": "idle"})

	c, _ := cardByID(t, i, projectID, card.ID)
	if c.Status == "running" {
		t.Fatalf("idle status left card running: %+v", c)
	}
	refreshCardRuntime(i, s.ID, runID)
	c, _ = cardByID(t, i, projectID, card.ID)
	if c.Status == "running" {
		t.Fatalf("usage refresh restored running after idle: %+v", c)
	}
}

// A usage refresh must derive running/idle from the live session, not preserve
// a stale card snapshot. This is the same status source used by session tabs
// and the composer's Stop button.
func TestUsageRefreshMatchesLiveSessionStatus(t *testing.T) {
	i, s := setupAbortTest(t, textSSE("unused"))
	projectID := store.ProjectID(i.Directory)
	card := linkCard(t, i, s, "Live runtime", "inprogress")
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	runID := i.beginRun(s.ID, cancel)
	i.SetRunStatus(s.ID, runID, StatusInfo{"type": "busy"})

	// Simulate the stale snapshot produced by the old event-type workaround.
	if _, _, err := board.SetRuntime(projectID, card.ID, board.Runtime{}); err != nil {
		t.Fatal(err)
	}
	refreshCardRuntime(i, s.ID, runID)
	c, _ := cardByID(t, i, projectID, card.ID)
	if !i.statusBusy(s.ID) {
		t.Fatal("test session is not busy")
	}
	if c.Status != "running" {
		t.Fatalf("busy session left card status %q, want running", c.Status)
	}

	i.SetRunStatus(s.ID, runID, StatusInfo{"type": "idle"})
	refreshCardRuntime(i, s.ID, runID)
	c, _ = cardByID(t, i, projectID, card.ID)
	if i.statusBusy(s.ID) {
		t.Fatal("test session is still busy")
	}
	if c.Status == "running" {
		t.Fatalf("idle session left card status %q, want idle", c.Status)
	}
}

// Moving a card to Done keeps its session link and does not abort the run.
// The current linked run must therefore keep the card's runtime in sync,
// while delayed writes from an older generation remain rejected.
func TestDoneCardRuntimeFollowsCurrentLinkedRun(t *testing.T) {
	i, s := setupAbortTest(t, textSSE("unused"))
	projectID := store.ProjectID(i.Directory)
	card := linkCard(t, i, s, "Done but active", "done")
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	oldRun := i.beginRun(s.ID, cancel)
	i.SetRunStatus(s.ID, oldRun, StatusInfo{"type": "busy"})
	_, currentCancel := context.WithCancel(context.Background())
	defer currentCancel()
	currentRun := i.beginRun(s.ID, currentCancel)
	i.SetRunStatus(s.ID, currentRun, StatusInfo{"type": "busy"})

	refreshCardRuntime(i, s.ID, currentRun)
	c, _ := cardByID(t, i, projectID, card.ID)
	if c.Column != "done" || c.Status != "running" {
		t.Fatalf("current run did not update done card: %+v", c)
	}

	// A delayed usage refresh from the previous generation must not overwrite
	// the current run's state, even though the session link is unchanged.
	if _, _, err := board.SetRuntime(projectID, card.ID, board.Runtime{Status: "waiting", StatusText: "stale"}); err != nil {
		t.Fatal(err)
	}
	refreshCardRuntime(i, s.ID, oldRun)
	c, _ = cardByID(t, i, projectID, card.ID)
	if c.Status != "waiting" || c.StatusText != "stale" {
		t.Fatalf("stale run changed done card runtime: %+v", c)
	}

	i.SetRunStatus(s.ID, currentRun, StatusInfo{"type": "idle"})
	c, _ = cardByID(t, i, projectID, card.ID)
	if c.Column != "done" || c.Status == "running" {
		t.Fatalf("idle current run left done card active: %+v", c)
	}
}

// The initial running snapshot is written before the prompt starts, so even
// an immediately finishing turn cannot be overwritten by a late start write.
func TestStartCardWritesRunningBeforePrompt(t *testing.T) {
	i, _ := setupAbortTest(t, textSSE("Done."))
	projectID := store.ProjectID(i.Directory)
	card, err := board.Add(projectID, "Fast card", board.AddOpts{})
	if err != nil {
		t.Fatal(err)
	}
	sessionID, err := startCard(i, projectID, card.ID)
	if err != nil {
		t.Fatal(err)
	}
	waitIdle(t, i, sessionID)
	c, _ := cardByID(t, i, projectID, card.ID)
	if c.Status == "running" {
		t.Fatalf("fast card remained running after idle: %+v", c)
	}
}
