package app

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Intellexie/intellexor/internal/board"
	"github.com/Intellexie/intellexor/internal/session"
	"github.com/Intellexie/intellexor/internal/store"
	"github.com/Intellexie/intellexor/internal/tool"
)

// Card starts must not inherit the global composer's thinking level. Cards
// created by a session inherit that session's active variant instead, and an
// explicit card variant wins over both.
func TestCardStartThinkingVariant(t *testing.T) {
	i, parent, rec := setupEffortTest(t)
	recordLastModel("test", "m", "low")
	projectID := store.ProjectID(i.Directory)

	start := func(card board.Card) *session.Session {
		t.Helper()
		rec.reset()
		sessID, err := startCard(i, projectID, card.ID)
		if err != nil {
			t.Fatal(err)
		}
		sess, err := i.Mgr.Find(sessID)
		if err != nil {
			t.Fatal(err)
		}
		waitUntil(t, 5*time.Second, func() bool {
			msgs, _ := i.Mgr.LoadMessages(sess)
			return len(msgs) >= 2
		})
		waitIdle(t, i, sessID)
		return sess
	}
	effort := func(sess *session.Session) string {
		t.Helper()
		msgs, err := i.Mgr.LoadMessages(sess)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range msgs {
			if u, ok := m.Info.(session.UserMessage); ok {
				return u.Model.Variant
			}
		}
		t.Fatal("card start recorded no user message")
		return ""
	}

	// A standalone card uses the provider default even though the global
	// composer selection is low.
	standalone, err := board.Add(projectID, "Standalone", board.AddOpts{})
	if err != nil {
		t.Fatal(err)
	}
	sess := start(standalone)
	if got := effort(sess); got != "" {
		t.Fatalf("standalone card variant = %q, want provider default", got)
	}
	if seen := rec.seen(); len(seen) != 1 || seen[0] != "medium" {
		t.Fatalf("standalone provider efforts = %v, want [medium]", seen)
	}

	// A card created by the board tool inherits the active turn's variant.
	bt, ok := registryFor(i).Get("board")
	if !ok {
		t.Fatal("board tool not registered")
	}
	res, err := bt.Run(&tool.Ctx{SessionID: parent.ID, Directory: i.Directory, Variant: "high"}, json.RawMessage(`{"action":"add","title":"Inherited"}`))
	if err != nil {
		t.Fatal(err)
	}
	inherited := res.Metadata["card"].(board.Card)
	if inherited.Variant != "high" {
		t.Fatalf("created card variant = %q, want high", inherited.Variant)
	}
	sess = start(inherited)
	if got := effort(sess); got != "high" {
		t.Fatalf("inherited card message variant = %q, want high", got)
	}
	if seen := rec.seen(); len(seen) != 1 || seen[0] != "high" {
		t.Fatalf("inherited provider efforts = %v, want [high]", seen)
	}

	// An explicit card variant overrides the creating session and global pick.
	explicit, err := board.Add(projectID, "Explicit", board.AddOpts{Variant: "minimal"})
	if err != nil {
		t.Fatal(err)
	}
	sess = start(explicit)
	if got := effort(sess); got != "minimal" {
		t.Fatalf("explicit card message variant = %q, want minimal", got)
	}
	if seen := rec.seen(); len(seen) != 1 || seen[0] != "minimal" {
		t.Fatalf("explicit provider efforts = %v, want [minimal]", seen)
	}

	// The UI/API alias "default" means the provider default, not a persisted
	// medium override.
	defaulted, err := board.Add(projectID, "Default alias", board.AddOpts{Variant: "default"})
	if err != nil {
		t.Fatal(err)
	}
	sess = start(defaulted)
	if got := effort(sess); got != "" {
		t.Fatalf("default-alias card message variant = %q, want empty", got)
	}
	if seen := rec.seen(); len(seen) != 1 || seen[0] != "medium" {
		t.Fatalf("default-alias provider efforts = %v, want [medium]", seen)
	}
}

func TestProcessorCarriesActiveVariantToTools(t *testing.T) {
	asst := &session.AssistantMessage{Variant: "high"}
	p := newProcessor(&Instance{}, &session.Session{}, asst)
	if p.variant != "high" {
		t.Fatalf("processor variant = %q, want high", p.variant)
	}
}
