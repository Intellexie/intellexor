package board

import (
	"os"
	"testing"

	"github.com/Intellexie/intellexor/internal/store"
)

// setup points the data dir at a fresh temp dir (the data dir is cached at
// package level, so every test needs its own).
func setup(t *testing.T) string {
	t.Helper()
	os.Setenv("INTELLEXOR_DATA", t.TempDir())
	store.ResetDataDirForTest()
	return store.ProjectID(t.TempDir())
}

// Cards can only be created in the open column: Add has no column parameter
// and always lands the card there, in creation order.
func TestAddOnlyCreatesInOpen(t *testing.T) {
	projectID := setup(t)

	first, err := Add(projectID, "First", AddOpts{})
	if err != nil {
		t.Fatal(err)
	}
	second, err := Add(projectID, "Second", AddOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if first.Column != "open" || second.Column != "open" {
		t.Fatalf("cards created in %q / %q, want open", first.Column, second.Column)
	}
	if second.Order <= first.Order {
		t.Fatalf("second card order %d should come after first %d", second.Order, first.Order)
	}

	cards, err := Get(projectID)
	if err != nil {
		t.Fatal(err)
	}
	if len(cards) != 2 {
		t.Fatalf("got %d cards, want 2", len(cards))
	}
}

// Attachments given at creation ride along on the card and survive a
// reload — they are prompted to the session when the card is started.
func TestAddPersistsAttachments(t *testing.T) {
	projectID := setup(t)

	atts := []Attachment{
		{Type: "file", MIME: "image/png", URL: "data:image/png;base64,AAAA", Filename: "shot.png"},
		{Type: "file", MIME: "text/plain", URL: "data:text/plain;base64,aGk=", Filename: "notes.txt"},
	}
	card, err := Add(projectID, "With attachments", AddOpts{Attachments: atts})
	if err != nil {
		t.Fatal(err)
	}
	if len(card.Attachments) != 2 {
		t.Fatalf("got %d attachments on the returned card, want 2", len(card.Attachments))
	}

	// Get always loads from disk, so this proves the attachments persisted
	cards, err := Get(projectID)
	if err != nil {
		t.Fatal(err)
	}
	if len(cards) != 1 || cards[0].ID != card.ID {
		t.Fatalf("reloaded cards = %+v, want the created card", cards)
	}
	if len(cards[0].Attachments) != 2 ||
		cards[0].Attachments[0].Filename != "shot.png" ||
		cards[0].Attachments[0].MIME != "image/png" ||
		cards[0].Attachments[1].Filename != "notes.txt" {
		t.Fatalf("attachments did not survive the reload: %+v", cards[0].Attachments)
	}
}

// A session can only be linked to a card that is still waiting in open and
// not owned by another session — the same precondition startCard enforces.
// Clearing a sessionID (empty string) is always allowed.
func TestUpdateRejectsSessionLinkOnNonOpenOrOwnedCard(t *testing.T) {
	projectID := setup(t)

	card, err := Add(projectID, "Guarded", AddOpts{})
	if err != nil {
		t.Fatal(err)
	}
	// link session A while the card is open (the start flow) — allowed
	col := "inprogress"
	sessA, sessB := "sess-a", "sess-b"
	if _, err := Update(projectID, card.ID, nil, &col, nil, &sessA); err != nil {
		t.Fatal(err)
	}
	// another session cannot take the card while it is linked to A
	if _, err := Update(projectID, card.ID, nil, nil, nil, &sessB); err != ErrBadSession {
		t.Fatalf("re-linking an owned card: err = %v, want ErrBadSession", err)
	}
	// no session can be linked to a card that already left open
	if _, err := Update(projectID, card.ID, nil, nil, nil, &sessA); err != ErrBadSession {
		t.Fatalf("re-linking an in-progress card: err = %v, want ErrBadSession", err)
	}
	// clearing the link is always allowed (the card goes back to open,
	// released from its session)
	open := "open"
	empty := ""
	if _, err := Update(projectID, card.ID, nil, &open, nil, &empty); err != nil {
		t.Fatal(err)
	}
	// and now B can take it
	if _, err := Update(projectID, card.ID, nil, &col, nil, &sessB); err != nil {
		t.Fatal(err)
	}
}

// Moving a card from inprogress back to open is the "stop" flow: the stale
// session link is cleared (so a fresh Start can link a new session) and
// OnStopped fires with the released session ID so the app layer can abort
// the agent. Moving to done keeps the link (View still works there).
func TestStopReturnsCardToOpenAndFiresOnStopped(t *testing.T) {
	projectID := setup(t)

	card, err := Add(projectID, "Stoppable", AddOpts{})
	if err != nil {
		t.Fatal(err)
	}
	col := "inprogress"
	sess := "sess-a"
	if _, err := Update(projectID, card.ID, nil, &col, nil, &sess); err != nil {
		t.Fatal(err)
	}

	stopped := ""
	prev := OnStopped
	OnStopped = func(pid, sid string) {
		if pid != projectID {
			t.Errorf("OnStopped projectID = %q, want %q", pid, projectID)
		}
		stopped = sid
	}
	defer func() { OnStopped = prev }()

	// drag back to open: the agent is stopped, but the session link is
	// KEPT — the conversation stays viewable and the card offers an
	// explicit unlink; a fresh Start replaces the link
	open := "open"
	updated, err := Update(projectID, card.ID, nil, &open, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if updated.SessionID != sess {
		t.Fatalf("session link lost on stop: %q, want %q", updated.SessionID, sess)
	}
	if stopped != sess {
		t.Fatalf("OnStopped sessionID = %q, want %q", stopped, sess)
	}

	// the card is waiting again: a fresh session can take it, replacing the
	// kept link
	sessB := "sess-b"
	if _, err := Update(projectID, card.ID, nil, &col, nil, &sessB); err != nil {
		t.Fatalf("re-starting a stopped card: %v", err)
	}

	// moving to done does NOT clear the link or fire OnStopped
	stopped = ""
	done := "done"
	if _, err := Update(projectID, card.ID, nil, &done, nil, nil); err != nil {
		t.Fatal(err)
	}
	cards, err := Get(projectID)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cards {
		if c.ID == card.ID && c.SessionID != sessB {
			t.Fatalf("moving to done cleared the session link: %+v", c)
		}
	}
	if stopped != "" {
		t.Fatalf("OnStopped fired for a move to done (session %q)", stopped)
	}
}

// The planning column is a waiting column like open: cards can be created
// there, linked to sessions, scheduled and targeted by done-links — and
// moving a card back to planning stops it (fires OnStopped, keeps the
// session link) just like moving it back to open.
func TestPlanningColumnBehavesLikeOpen(t *testing.T) {
	projectID := setup(t)

	card, err := Add(projectID, "Idea", AddOpts{Column: "planning"})
	if err != nil {
		t.Fatal(err)
	}
	if card.Column != "planning" {
		t.Fatalf("card created in %q, want planning", card.Column)
	}
	if _, err := Add(projectID, "Bad", AddOpts{Column: "done"}); err != ErrBadColumn {
		t.Fatalf("creating in done: got %v, want ErrBadColumn", err)
	}

	// schedules are allowed from planning (while the card is unowned)
	if _, err := SetSchedule(projectID, card.ID, 12345); err != nil {
		t.Fatalf("schedule from planning failed: %v", err)
	}
	// and so are session links
	sess := "ses_planning"
	if _, err := Update(projectID, card.ID, nil, nil, nil, &sess); err != nil {
		t.Fatalf("link from planning failed: %v", err)
	}
	// and so are done-link targets
	target, err := Add(projectID, "Target", AddOpts{Column: "planning"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := SetLink(projectID, card.ID, target.ID); err != nil {
		t.Fatalf("link target in planning rejected: %v", err)
	}

	// moving a waiting card to inprogress consumes the schedule
	inprogress := "inprogress"
	if _, err := Update(projectID, card.ID, nil, &inprogress, nil, nil); err != nil {
		t.Fatal(err)
	}
	if c, _ := findCard(projectID, card.ID); c.StartAt != 0 {
		t.Fatalf("startAt %d survived the start, want 0", c.StartAt)
	}

	// moving back to planning stops the card: hook fired, link kept
	stopped := make(chan string, 1)
	OnStopped = func(_ string, sessionID string) { stopped <- sessionID }
	defer func() { OnStopped = nil }()
	if _, err := Update(projectID, card.ID, nil, strPtr("planning"), nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := <-stopped; got != sess {
		t.Fatalf("OnStopped fired with %q, want %q", got, sess)
	}
	if c, _ := findCard(projectID, card.ID); c.SessionID != sess {
		t.Fatalf("session link = %q, want %q kept after the move back to planning", c.SessionID, sess)
	}
}

// DetachSession clears the session link (and the review-session link) of
// every card referencing the session — the cleanup that runs when a session
// is deleted, so no card keeps pointing at a conversation that is gone.
func TestDetachSession(t *testing.T) {
	projectID := setup(t)

	card, err := Add(projectID, "Linked", AddOpts{})
	if err != nil {
		t.Fatal(err)
	}
	review, err := Add(projectID, "Reviewing", AddOpts{})
	if err != nil {
		t.Fatal(err)
	}
	unrelated, err := Add(projectID, "Unrelated", AddOpts{})
	if err != nil {
		t.Fatal(err)
	}

	sess := "ses_gone"
	inprogress := "inprogress"
	if _, err := Update(projectID, card.ID, nil, &inprogress, nil, &sess); err != nil {
		t.Fatal(err)
	}
	// set the review-session link directly through Edit
	if _, err := Edit(projectID, review.ID, func(c *Card) error { c.ReviewSessionID = sess; return nil }); err != nil {
		t.Fatal(err)
	}

	changed, err := DetachSession(projectID, sess)
	if err != nil {
		t.Fatal(err)
	}
	if len(changed) != 2 {
		t.Fatalf("DetachSession changed %v, want both linked cards", changed)
	}
	for _, id := range changed {
		if id != card.ID && id != review.ID {
			t.Fatalf("unexpected card %q detached", id)
		}
	}
	if c, _ := findCard(projectID, card.ID); c.SessionID != "" {
		t.Fatalf("session link %q survived DetachSession", c.SessionID)
	}
	if c, _ := findCard(projectID, review.ID); c.ReviewSessionID != "" {
		t.Fatalf("review-session link %q survived DetachSession", c.ReviewSessionID)
	}
	if c, _ := findCard(projectID, unrelated.ID); c.SessionID != "" || c.ReviewSessionID != "" {
		t.Fatalf("unrelated card touched: %+v", c)
	}

	// detaching again is a no-op
	changed, err = DetachSession(projectID, sess)
	if err != nil || len(changed) != 0 {
		t.Fatalf("second DetachSession = %v, %v; want none", changed, err)
	}
}
