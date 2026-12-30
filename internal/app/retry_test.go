package app

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Intellexie/intellexor/internal/session"
	"github.com/Intellexie/intellexor/internal/util"
)

// A non-retryable provider failure leaves an error card. Once the endpoint is
// healthy, manual retry must resume that same user turn: no second user
// message, no replayed partial assistant text, and the original attachments
// still present in the request.
func TestRetryResumesFailedTurnWithoutDuplicatingUserMessage(t *testing.T) {
	var calls int32
	var mu sync.Mutex
	var retryBody string
	h := func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "title generator") {
			respondEmptyStop(w)
			return
		}
		if atomic.AddInt32(&calls, 1) == 1 {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		mu.Lock()
		retryBody = string(body)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"recovered\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}
	i, s := setupAbortTest(t, h)

	attachment, _ := json.Marshal(map[string]any{
		"type": "file", "mime": "text/plain", "filename": "note.txt",
		"url": "data:text/plain;base64,YXR0YWNoZWQ=",
	})
	text, _ := json.Marshal(map[string]any{"type": "text", "text": "original prompt"})
	wp, err := i.Prompt(s, PromptInput{Agent: "build", Variant: "high", Parts: []json.RawMessage{text, attachment}})
	if err != nil {
		t.Fatal(err)
	}
	failed, ok := wp.Info.(session.AssistantMessage)
	if !ok || failed.Error == nil {
		t.Fatalf("expected a failed assistant message, got %+v", wp.Info)
	}

	wp, err = i.Retry(s, failed.ID)
	if err != nil {
		t.Fatalf("retry failed: %v", err)
	}
	recovered, ok := wp.Info.(session.AssistantMessage)
	if !ok || recovered.Error != nil || recovered.Finish != "stop" {
		t.Fatalf("retry did not recover: %+v", wp.Info)
	}
	if recovered.ParentID != failed.ParentID {
		t.Fatalf("retry changed parent from %q to %q", failed.ParentID, recovered.ParentID)
	}
	if recovered.Variant != "high" {
		t.Fatalf("retry lost thinking effort: %q", recovered.Variant)
	}

	msgs, err := i.Mgr.LoadMessages(s)
	if err != nil {
		t.Fatal(err)
	}
	if got := userTexts(msgs); len(got) != 1 || got[0] != "original prompt" {
		t.Fatalf("retry duplicated or changed the user message: %v", got)
	}
	if len(msgs) != 2 {
		t.Fatalf("failed attempt was not replaced cleanly: %d messages", len(msgs))
	}
	if msgs[0].Info.(session.UserMessage).ID != failed.ParentID {
		t.Fatal("original user message ID was not preserved")
	}
	if len(msgs[0].Parts) != 2 || msgs[0].Parts[1].Type != "file" {
		t.Fatalf("original attachment was not preserved: %+v", msgs[0].Parts)
	}

	mu.Lock()
	body := retryBody
	mu.Unlock()
	if !strings.Contains(body, "original prompt") || !strings.Contains(body, "attached") {
		t.Fatalf("retry request lost the original prompt or attachment: %s", body)
	}
	if strings.Count(body, "original prompt") != 1 {
		t.Fatalf("retry request duplicated the user prompt: %s", body)
	}
}

// Clicking Retry on an old error card must not delete or rerun over newer
// conversation turns.
func TestRetryRejectsStaleErrorCard(t *testing.T) {
	h := func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "title generator") {
			respondEmptyStop(w)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}
	i, s := setupAbortTest(t, h)
	if _, err := i.Prompt(s, textInput("first")); err != nil {
		t.Fatal(err)
	}
	msgs, _ := i.Mgr.LoadMessages(s)
	firstAssistant := msgs[len(msgs)-1].Info.(session.AssistantMessage)
	firstAssistant.Error = session.NewNamedError("APIError", map[string]any{"message": "old failure"})
	if err := i.Mgr.SaveMessage(s, firstAssistant); err != nil {
		t.Fatal(err)
	}
	if _, err := i.Prompt(s, textInput("second")); err != nil {
		t.Fatal(err)
	}

	if _, err := i.Retry(s, firstAssistant.ID); err == nil {
		t.Fatal("expected stale retry to be rejected")
	}
	msgs, _ = i.Mgr.LoadMessages(s)
	if got := userTexts(msgs); len(got) != 2 || got[0] != "first" || got[1] != "second" {
		t.Fatalf("stale retry changed the conversation: %v", got)
	}
}

// A failed attempt that already completed tools resumes from those saved
// results. The failed message is retained for history and the tools are not
// executed again.
func TestRetryResumesAfterCompletedToolWithoutRerunningIt(t *testing.T) {
	var requestBody string
	i, s := setupAbortTest(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requestBody = string(body)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"continued\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	})
	user := session.UserMessage{ID: util.ID("msg"), SessionID: s.ID, Role: "user", Agent: "build"}
	if err := i.Mgr.SaveMessage(s, user); err != nil {
		t.Fatal(err)
	}
	if err := i.Mgr.SavePart(s, session.Part{ID: util.ID("prt"), SessionID: s.ID, MessageID: user.ID, Type: "text", Text: "run tool"}); err != nil {
		t.Fatal(err)
	}
	failed := session.AssistantMessage{
		ID: util.ID("msg"), SessionID: s.ID, Role: "assistant", ParentID: user.ID,
		Error: session.NewNamedError("APIError", map[string]any{"message": "connection lost"}),
	}
	if err := i.Mgr.SaveMessage(s, failed); err != nil {
		t.Fatal(err)
	}
	if err := i.Mgr.SavePart(s, session.Part{
		ID: util.ID("prt"), SessionID: s.ID, MessageID: failed.ID, Type: "text", Text: "partial failed output",
	}); err != nil {
		t.Fatal(err)
	}
	if err := i.Mgr.SavePart(s, session.Part{
		ID: util.ID("prt"), SessionID: s.ID, MessageID: failed.ID, Type: "tool", CallID: "call_1", Tool: "bash",
		State: &session.ToolState{Status: "completed", Input: map[string]any{"command": "echo once"}, Output: "already ran"},
	}); err != nil {
		t.Fatal(err)
	}

	wp, err := i.Retry(s, failed.ID)
	if err != nil {
		t.Fatalf("retry after completed tool failed: %v", err)
	}
	if a := wp.Info.(session.AssistantMessage); a.Error != nil {
		t.Fatalf("retry did not continue: %+v", a.Error)
	}
	msgs, _ := i.Mgr.LoadMessages(s)
	if len(msgs) != 3 {
		t.Fatalf("expected original user, failed tool attempt, and continuation; got %d", len(msgs))
	}
	if messageIDOf(msgs[1].Info) != failed.ID {
		t.Fatal("failed attempt with saved tool results was deleted")
	}
	var toolCalls int
	for _, m := range msgs {
		for _, p := range m.Parts {
			if p.Type == "tool" && p.CallID == "call_1" {
				toolCalls++
			}
		}
	}
	if toolCalls != 1 {
		t.Fatalf("completed tool was duplicated: %d parts", toolCalls)
	}
	if !strings.Contains(requestBody, "already ran") || !strings.Contains(requestBody, "call_1") {
		t.Fatalf("continuation request did not include the saved tool result: %s", requestBody)
	}
	if strings.Contains(requestBody, "partial failed output") {
		t.Fatalf("continuation request replayed failed partial text: %s", requestBody)
	}
}

// If the provider is still unresolvable when Retry is clicked, the existing
// user turn must remain single and the new error card must replace the old one.
func TestRetryProviderFailureDoesNotDuplicateUserMessage(t *testing.T) {
	cfg := `{
		"model": "nonexistent/m",
		"provider": {}
	}`
	i, s := setupTitleTest(t, cfg)
	wp, err := i.Prompt(s, textInput("hello"))
	if err == nil {
		t.Fatal("expected initial provider failure")
	}
	failed := wp.Info.(session.AssistantMessage)

	_, err = i.Retry(s, failed.ID)
	if err == nil {
		t.Fatal("expected retry to fail while provider is unresolvable")
	}
	msgs, loadErr := i.Mgr.LoadMessages(s)
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if got := userTexts(msgs); len(got) != 1 || got[0] != "hello" {
		t.Fatalf("failed retry duplicated the user message: %v", got)
	}
	if len(msgs) != 2 {
		t.Fatalf("expected one user turn and one replacement error, got %d messages", len(msgs))
	}
	latest := msgs[1].Info.(session.AssistantMessage)
	if latest.ID == failed.ID || latest.Error == nil || latest.ParentID != failed.ParentID {
		t.Fatalf("retry did not replace the error card correctly: old=%+v new=%+v", failed, latest)
	}
}

// Retrying a subagent resumes only that child session's failed turn. The
// parent is not resumed, modified, or notified; its transcript stays as-is.
func TestRetryResumesSubagentSessionOnly(t *testing.T) {
	var calls int32
	h := func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "title generator") {
			respondEmptyStop(w)
			return
		}
		if atomic.AddInt32(&calls, 1) == 1 {
			http.Error(w, "connection lost", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"child recovered\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}
	i, parent := setupAbortTest(t, h)
	child := &session.Session{
		ProjectID: parent.ProjectID, Directory: parent.Directory,
		ParentID: parent.ID, Title: "child", Agent: "general",
	}
	if err := i.Mgr.Create(child); err != nil {
		t.Fatal(err)
	}
	wp, err := i.Prompt(child, textInput("look around"))
	if err != nil {
		t.Fatal(err)
	}
	failed := wp.Info.(session.AssistantMessage)
	if failed.Error == nil {
		t.Fatal("expected the child turn to fail")
	}
	parentBefore, err := i.Mgr.LoadMessages(parent)
	if err != nil {
		t.Fatal(err)
	}

	wp, err = i.Retry(child, failed.ID)
	if err != nil {
		t.Fatalf("child retry failed: %v", err)
	}
	recovered := wp.Info.(session.AssistantMessage)
	if recovered.Error != nil || recovered.ParentID != failed.ParentID {
		t.Fatalf("child did not recover its original turn: %+v", recovered)
	}
	childMsgs, _ := i.Mgr.LoadMessages(child)
	if got := userTexts(childMsgs); len(got) != 1 || got[0] != "look around" {
		t.Fatalf("child retry duplicated its user message: %v", got)
	}
	if len(childMsgs) != 2 {
		t.Fatalf("failed child attempt was not replaced: %d messages", len(childMsgs))
	}
	parentAfter, _ := i.Mgr.LoadMessages(parent)
	if len(parentAfter) != len(parentBefore) {
		t.Fatalf("child retry changed the parent transcript: before=%d after=%d", len(parentBefore), len(parentAfter))
	}
	for idx := range parentBefore {
		if messageIDOf(parentBefore[idx].Info) != messageIDOf(parentAfter[idx].Info) {
			t.Fatal("child retry changed a parent message")
		}
	}
}

// Retry uses the same abort registration as a normal prompt, so Stop remains
// effective while the replacement request is running.
func TestRetryCanBeAborted(t *testing.T) {
	i, s := setupAbortTest(t, slowSSE(500, 10*time.Millisecond))
	user := session.UserMessage{ID: util.ID("msg"), SessionID: s.ID, Role: "user", Agent: "build"}
	if err := i.Mgr.SaveMessage(s, user); err != nil {
		t.Fatal(err)
	}
	if err := i.Mgr.SavePart(s, session.Part{ID: "prt_text", SessionID: s.ID, MessageID: user.ID, Type: "text", Text: "hello"}); err != nil {
		t.Fatal(err)
	}
	failed := session.AssistantMessage{
		ID: util.ID("msg"), SessionID: s.ID, Role: "assistant", ParentID: user.ID,
		Error: session.NewNamedError("APIError", map[string]any{"message": "connection lost"}),
	}
	if err := i.Mgr.SaveMessage(s, failed); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := i.Retry(s, failed.ID)
		done <- err
	}()
	waitUntil(t, 5*time.Second, func() bool { return i.statusBusy(s.ID) })
	i.Abort(s.ID)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("aborted retry returned an error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("retry did not stop after abort")
	}
	msgs, _ := i.Mgr.LoadMessages(s)
	if got := userTexts(msgs); len(got) != 1 {
		t.Fatalf("aborted retry duplicated the user message: %v", got)
	}
	last := msgs[len(msgs)-1].Info.(session.AssistantMessage)
	if last.Error == nil || last.Error.Name != "MessageAbortedError" {
		t.Fatalf("expected aborted replacement attempt, got %+v", last.Error)
	}
}
