package app

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Intellexie/intellexor/internal/board"
	"github.com/Intellexie/intellexor/internal/store"
)

// A dependency-started card must not be left showing "running" after its
// session has gone idle. startCard used to launch the prompt before writing
// the initial running runtime, so a fast turn could go idle first and the
// late start write would restore the spinner. The provider is held until the
// initial runtime write is visible, making that interleaving deterministic.
func TestDependencyStartedCardDoesNotRegressToRunningAfterIdle(t *testing.T) {
	providerStarted := make(chan struct{})
	releaseProvider := make(chan struct{})
	h := func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "title generator") {
			respondEmptyStop(w)
			return
		}
		select {
		case <-providerStarted:
		default:
			close(providerStarted)
		}
		select {
		case <-releaseProvider:
		case <-r.Context().Done():
			return
		}
		textSSE("Done.")(w, r)
	}
	i, sourceSession := setupAbortTest(t, h)
	projectID := store.ProjectID(i.Directory)
	source := linkCard(t, i, sourceSession, "Source", "inprogress")
	followup, err := board.Add(projectID, "Follow up", board.AddOpts{BlockedBy: []string{source.ID}})
	if err != nil {
		t.Fatal(err)
	}

	done := "done"
	if _, err := board.Update(projectID, source.ID, nil, &done, nil, nil); err != nil {
		t.Fatal(err)
	}

	var sessionID string
	waitUntil(t, 5*time.Second, func() bool {
		c, _ := cardByID(t, i, projectID, followup.ID)
		sessionID = c.SessionID
		return sessionID != "" && c.Status == "running"
	})
	if sessionID == "" {
		t.Fatal("dependency did not start the follow-up card")
	}
	select {
	case <-providerStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("follow-up provider request did not start")
	}
	close(releaseProvider)
	waitIdle(t, i, sessionID)

	// Allow any late start/runtime write to land before asserting the final
	// state; the bug is precisely a write that happens after idle.
	time.Sleep(100 * time.Millisecond)
	c, _ := cardByID(t, i, projectID, followup.ID)
	if i.statusBusy(sessionID) {
		t.Fatal("session is still busy")
	}
	if c.Status == "running" {
		t.Fatalf("idle session left card status %q (startedAt=%d)", c.Status, c.StartedAt)
	}
}
