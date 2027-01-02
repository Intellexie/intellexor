package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Intellexie/intellexor/internal/board"
	"github.com/Intellexie/intellexor/internal/question"
	"github.com/Intellexie/intellexor/internal/session"
	"github.com/Intellexie/intellexor/internal/store"
	"github.com/Intellexie/intellexor/internal/util"
	"github.com/Intellexie/intellexor/internal/worktree"
)

// GET /session/{id}/message must support lazy-history paging: ?before=<id>
// returns the page of display units strictly older than the cursor, so the
// web UI can load earlier messages on scroll-to-top.
func TestSessionMessagesBeforeCursor(t *testing.T) {
	t.Setenv("INTELLEXOR_DATA", t.TempDir())
	store.ResetDataDirForTest()
	s := New(t.TempDir(), "test")
	in := s.Instance("")

	sess := &session.Session{ProjectID: projectIDOf(s.DefaultDir), Directory: s.DefaultDir, Title: "paging"}
	if err := in.Mgr.Create(sess); err != nil {
		t.Fatal(err)
	}
	// five one-unit messages: msg_1..msg_5 (a text part makes each a
	// visible display unit)
	for i := 1; i <= 5; i++ {
		id := "msg_" + string(rune('0'+i))
		if err := in.Mgr.SaveMessage(sess, session.UserMessage{ID: id, SessionID: sess.ID, Role: "user"}); err != nil {
			t.Fatal(err)
		}
		if err := in.Mgr.SavePart(sess, session.Part{ID: "prt_" + id, SessionID: sess.ID, MessageID: id, Type: "text", Text: "hi"}); err != nil {
			t.Fatal(err)
		}
	}

	h := s.Handler()
	get := func(q string) ([]string, int) {
		req := httptest.NewRequest("GET", "/session/"+sess.ID+"/message"+q, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Logf("non-200 body: %s", rec.Body.String())
			return nil, rec.Code
		}
		var msgs []struct {
			Info struct {
				ID   string `json:"id"`
				Role string `json:"role"`
			} `json:"info"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &msgs); err != nil {
			t.Fatalf("body not a message list: %v (%q)", err, rec.Body.String())
		}
		var ids []string
		for _, m := range msgs {
			ids = append(ids, m.Info.ID)
		}
		return ids, rec.Code
	}

	// tail window: the last two messages
	ids, code := get("?limit=2")
	if code != 200 {
		t.Fatalf("tail code = %d", code)
	}
	if len(ids) != 2 || ids[0] != "msg_4" || ids[1] != "msg_5" {
		t.Fatalf("tail: got %v (code %d)", ids, code)
	}

	// page before msg_4: everything older, oldest first
	ids, code = get("?limit=10&before=msg_4")
	if code != 200 || len(ids) != 3 || ids[0] != "msg_1" || ids[2] != "msg_3" {
		t.Fatalf("before page: got %v (code %d)", ids, code)
	}

	// the cursor itself is exclusive
	ids, _ = get("?limit=10&before=msg_3")
	if len(ids) != 2 || ids[1] == "msg_3" {
		t.Fatalf("cursor leaked into page: %v", ids)
	}

	// an unknown cursor ends pagination with an empty page
	ids, _ = get("?limit=10&before=msg_nope")
	if len(ids) != 0 {
		t.Fatalf("unknown cursor: got %v", ids)
	}

	// a bad limit is a 400, not a silent full load
	_, code = get("?limit=0&before=msg_3")
	if code != 400 {
		t.Fatalf("invalid limit status = %d, want 400", code)
	}
}

func TestSessionRetryValidatesRequest(t *testing.T) {
	t.Setenv("INTELLEXOR_DATA", t.TempDir())
	store.ResetDataDirForTest()
	s := New(t.TempDir(), "test")
	in := s.Instance("")
	t.Cleanup(func() {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) && len(in.Statuses()) > 0 {
			time.Sleep(10 * time.Millisecond)
		}
	})
	sess := &session.Session{ProjectID: projectIDOf(s.DefaultDir), Directory: s.DefaultDir, Title: "retry"}
	if err := in.Mgr.Create(sess); err != nil {
		t.Fatal(err)
	}
	user := session.UserMessage{ID: util.ID("msg"), SessionID: sess.ID, Role: "user", Agent: "build"}
	if err := in.Mgr.SaveMessage(sess, user); err != nil {
		t.Fatal(err)
	}
	if err := in.Mgr.SavePart(sess, session.Part{ID: util.ID("prt"), SessionID: sess.ID, MessageID: user.ID, Type: "text", Text: "hello"}); err != nil {
		t.Fatal(err)
	}
	failed := session.AssistantMessage{
		ID: util.ID("msg"), SessionID: sess.ID, Role: "assistant", ParentID: user.ID,
		Error: session.NewNamedError("APIError", map[string]any{"message": "connection lost"}),
	}
	if err := in.Mgr.SaveMessage(sess, failed); err != nil {
		t.Fatal(err)
	}

	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/session/"+sess.ID+"/retry", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec
	}
	if rec := post(`{}`); rec.Code != 400 || !strings.Contains(rec.Body.String(), "messageID is required") {
		t.Fatalf("missing messageID: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := post(`{"messageID":"msg_stale"}`); rec.Code != 400 || !strings.Contains(rec.Body.String(), "only the latest") {
		t.Fatalf("stale messageID: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// A valid request is accepted asynchronously. Provider resolution fails in
	// this bare test instance, but that happens after the 204 and must not
	// change the request contract.
	if rec := post(`{"messageID":` + strconv.Quote(failed.ID) + `}`); rec.Code != 204 {
		t.Fatalf("valid retry: code=%d body=%s", rec.Code, rec.Body.String())
	}
}

func linkedBlockedCard(t *testing.T, projectID, sessionID string) board.Card {
	t.Helper()
	card, err := board.Add(projectID, "Needs input", board.AddOpts{})
	if err != nil {
		t.Fatal(err)
	}
	blocked := "blocked"
	updated, err := board.Update(projectID, card.ID, nil, &blocked, nil, &sessionID)
	if err != nil {
		t.Fatal(err)
	}
	return updated
}

func serverCard(t *testing.T, projectID, cardID string) board.Card {
	t.Helper()
	cards, err := board.Get(projectID)
	if err != nil {
		t.Fatal(err)
	}
	for _, card := range cards {
		if card.ID == cardID {
			return card
		}
	}
	t.Fatalf("card %s not found", cardID)
	return board.Card{}
}

func waitForQuestion(t *testing.T, svc *question.Service, sessionID string) question.Request {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if pending := svc.PendingFor(sessionID); len(pending) > 0 {
			return pending[0]
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("question for session %s did not become pending", sessionID)
	return question.Request{}
}

// Archiving a blocked session releases its question and returns the card to
// open while retaining the historical session link. Title changes in the same
// request are still saved.
func TestArchiveSessionRecoversBlockedCardRoute(t *testing.T) {
	t.Setenv("INTELLEXOR_DATA", t.TempDir())
	store.ResetDataDirForTest()
	s := New(t.TempDir(), "test")
	in := s.Instance("")
	sess := &session.Session{ProjectID: projectIDOf(s.DefaultDir), Directory: s.DefaultDir, Title: "archive"}
	if err := in.Mgr.Create(sess); err != nil {
		t.Fatal(err)
	}
	card := linkedBlockedCard(t, sess.ProjectID, sess.ID)
	askDone := make(chan error, 1)
	go func() {
		_, err := in.Quest.Ask(context.Background(), sess.ID, []question.Q{{Question: "Wait?"}}, nil)
		askDone <- err
	}()
	waitForQuestion(t, in.Quest, sess.ID)
	req := httptest.NewRequest(http.MethodPatch, "/session/"+sess.ID, strings.NewReader(`{"title":"renamed","time":{"archived":123}}`))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("archive status=%d body=%s", rec.Code, rec.Body.String())
	}
	select {
	case <-askDone:
	case <-time.After(5 * time.Second):
		t.Fatal("archive did not release pending question")
	}
	updated := serverCard(t, sess.ProjectID, card.ID)
	if updated.Column != "open" || updated.SessionID != sess.ID || updated.Status != "" {
		t.Fatalf("archived card=%+v, want open with historical link", updated)
	}
	fresh, err := in.Mgr.Find(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.Title != "renamed" || fresh.Time.Archived == nil || *fresh.Time.Archived != 123 {
		t.Fatalf("archive/title not saved: %+v", fresh)
	}
}

// Deleting a blocked session releases its question and detaches/recover the
// card so it can be started again.
func TestDeleteSessionRecoversBlockedCardRoute(t *testing.T) {
	t.Setenv("INTELLEXOR_DATA", t.TempDir())
	store.ResetDataDirForTest()
	s := New(t.TempDir(), "test")
	in := s.Instance("")
	sess := &session.Session{ProjectID: projectIDOf(s.DefaultDir), Directory: s.DefaultDir, Title: "delete"}
	if err := in.Mgr.Create(sess); err != nil {
		t.Fatal(err)
	}
	card := linkedBlockedCard(t, sess.ProjectID, sess.ID)
	askDone := make(chan error, 1)
	go func() {
		_, err := in.Quest.Ask(context.Background(), sess.ID, []question.Q{{Question: "Wait?"}}, nil)
		askDone <- err
	}()
	waitForQuestion(t, in.Quest, sess.ID)
	req := httptest.NewRequest(http.MethodDelete, "/session/"+sess.ID, nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("delete status=%d body=%s", rec.Code, rec.Body.String())
	}
	select {
	case <-askDone:
	case <-time.After(5 * time.Second):
		t.Fatal("delete did not release pending question")
	}
	updated := serverCard(t, sess.ProjectID, card.ID)
	if updated.Column != "open" || updated.SessionID != "" || updated.Status != "" {
		t.Fatalf("deleted card=%+v, want clean open card", updated)
	}
}

// A question held by the parent instance remains replyable through a request
// addressed to a second instance for the same project/worktree. The reply must
// go to the service holding the request, not merely the session-directory owner.
func TestQuestionReplyRoutesToPendingServiceAcrossInstances(t *testing.T) {
	t.Setenv("INTELLEXOR_DATA", t.TempDir())
	store.ResetDataDirForTest()
	root := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"config", "user.email", "test@example.com"}, {"config", "user.name", "Test"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "tracked.txt"}, {"commit", "-qm", "base"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	wt, err := worktree.Create(root, "question-route", worktree.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = worktree.Remove(root, wt) })
	other := wt.Path
	s := New(root, "test")
	parent := s.Instance(root)
	worktreeInstance := s.Instance(other)
	// Both directories represent the same project through the real worktree's
	// git identity; the pending request itself lives only on the parent.
	projectID := projectIDOf(root)
	sess := &session.Session{ProjectID: projectID, Directory: other, Title: "isolated"}
	if err := parent.Mgr.Create(sess); err != nil {
		t.Fatal(err)
	}
	askDone := make(chan error, 1)
	go func() {
		_, err := parent.Quest.Ask(context.Background(), sess.ID, []question.Q{{Question: "Which?"}}, nil)
		askDone <- err
	}()
	requestID := waitForQuestion(t, parent.Quest, sess.ID).ID
	req := httptest.NewRequest(http.MethodPost, "/question/"+requestID+"/reply?directory="+other, strings.NewReader(`{"answers":[["A"]]}`))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("reply status=%d body=%s", rec.Code, rec.Body.String())
	}
	select {
	case err := <-askDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reply did not reach the parent question service")
	}
	if len(worktreeInstance.Quest.Pending()) != 0 || len(parent.Quest.Pending()) != 0 {
		t.Fatal("question remained pending after cross-instance reply")
	}
}
