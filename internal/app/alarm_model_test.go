package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Intellexie/intellexor/internal/alarm"
	"github.com/Intellexie/intellexor/internal/session"
	"github.com/Intellexie/intellexor/internal/store"
	"github.com/Intellexie/intellexor/internal/util"
)

// Scheduled prompts (alarm wake-ups, board watchers) must run on the model
// the user picked in the composer — not the model the session was created
// with. The composer's pick arrives per prompt and is persisted onto the
// session; on-behalf prompts resolve it from the newest user message.

// setupTwoModelTest is setupAbortTest with a second model (test/m2) to
// switch to.
func setupTwoModelTest(t *testing.T) (*Instance, *session.Session) {
	t.Helper()
	os.Setenv("INTELLEXOR_DATA", t.TempDir())
	store.ResetDataDirForTest()

	srv := httptest.NewServer(http.HandlerFunc(respondEmptyStopHandler))
	t.Cleanup(srv.Close)
	work := t.TempDir()
	cfg := fmt.Sprintf(`{
		"model": "test/m",
		"small_model": "test/m",
		"board": {"auto_review": false},
		"provider": {"test": {"name": "test",
			"options": {"baseURL": %q, "apiKey": "k"},
			"models": {"m": {"name": "m", "tool_call": true,
				"limit": {"context": 100000, "output": 4096}},
				"m2": {"name": "m2", "tool_call": true,
				"limit": {"context": 100000, "output": 4096}}}}}
	}`, srv.URL+"/v1")
	if err := os.WriteFile(filepath.Join(work, "intellexor.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}

	i := New(work)
	s := &session.Session{ProjectID: store.ProjectID(work), Directory: work, Title: "composer model test"}
	if err := i.Mgr.Create(s); err != nil {
		t.Fatal(err)
	}
	return i, s
}

// Sending a prompt with a composer-picked model persists it on the session,
// so later server-side prompts resolve to it.
func TestPromptSyncsSessionModel(t *testing.T) {
	i, s := setupTwoModelTest(t)

	if _, err := i.Prompt(s, PromptInput{
		Agent: "build",
		Model: &ModelSel{ProviderID: "test", ModelID: "m2"},
		Parts: []json.RawMessage{mustJSON(map[string]any{"type": "text", "text": "hi"})},
	}); err != nil {
		t.Fatal(err)
	}

	fresh, err := i.Mgr.Find(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.Model == nil || fresh.Model.ProviderID != "test" || fresh.Model.ID != "m2" {
		t.Fatalf("session model = %+v, want test/m2", fresh.Model)
	}
}

// End-to-end: the user switches to test/m2 in the composer and keeps
// chatting; a due alarm must wake the session on test/m2, not the
// creation-time test/m.
func TestAlarmUsesComposerModel(t *testing.T) {
	i, s := setupTwoModelTest(t)
	pid := store.ProjectID(i.Directory)

	// the user picked m2 in the composer and sent a message
	if _, err := i.Prompt(s, PromptInput{
		Agent: "build",
		Model: &ModelSel{ProviderID: "test", ModelID: "m2"},
		Parts: []json.RawMessage{mustJSON(map[string]any{"type": "text", "text": "run the build"})},
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := alarm.Add(pid, s.ID, util.Now()/1000-1, "build finished"); err != nil {
		t.Fatal(err)
	}
	sweepAlarms(i, pid, util.Now()/1000)

	// the wake-up turn runs asynchronously; wait for its assistant message
	var woke *session.AssistantMessage
	waitUntil(t, 10*time.Second, func() bool {
		msgs, err := i.Mgr.LoadMessages(s)
		if err != nil {
			return false
		}
		for j := len(msgs) - 1; j >= 0; j-- {
			if u, ok := msgs[j].Info.(session.UserMessage); ok && strings.HasPrefix(userTextOf(msgs, u.ID), "alarm-triggered") {
				if a, ok := lastAssistantFor(msgs, u.ID); ok {
					woke = &a
					return true
				}
			}
		}
		return false
	})
	if woke == nil {
		t.Fatal("alarm never woke the session")
	}
	if woke.ProviderID != "test" || woke.ModelID != "m2" {
		t.Fatalf("alarm turn ran on %s/%s, want test/m2 (the composer pick)", woke.ProviderID, woke.ModelID)
	}
}

func userTextOf(msgs []session.WithParts, msgID string) string {
	for _, m := range msgs {
		if messageIDOf(m.Info) != msgID {
			continue
		}
		for _, p := range m.Parts {
			if p.Text != "" {
				return p.Text
			}
		}
	}
	return ""
}

func lastAssistantFor(msgs []session.WithParts, parentID string) (session.AssistantMessage, bool) {
	for j := len(msgs) - 1; j >= 0; j-- {
		if a, ok := msgs[j].Info.(session.AssistantMessage); ok && a.ParentID == parentID {
			return a, true
		}
	}
	return session.AssistantMessage{}, false
}
