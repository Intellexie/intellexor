package app

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/Intellexie/intellexor/internal/session"
	"github.com/Intellexie/intellexor/internal/store"
	"github.com/Intellexie/intellexor/internal/tool"
)

// lastModelTestInstance builds an instance with one provider exposing two
// models (m, m2) and a config default pointing at a provider that does not
// exist — so any run that does not name a model explicitly must come from
// the global last-selected state (or an agent override), never from the
// config fallback.
func lastModelTestInstance(t *testing.T, extraCfg string) (*Instance, *session.Session) {
	t.Helper()
	os.Setenv("INTELLEXOR_DATA", t.TempDir())
	store.ResetDataDirForTest()

	srv := httptest.NewServer(textSSE("Working on it."))
	t.Cleanup(srv.Close)

	work := t.TempDir()
	cfg := fmt.Sprintf(`{
		"model": "minimax/bad",
		"small_model": "test/m",
		"board": {"auto_review": false},
		%s
		"provider": {"test": {"name": "test",
			"options": {"baseURL": %q, "apiKey": "k"},
			"models": {"m": {"name": "m", "tool_call": true,
				"limit": {"context": 100000, "output": 4096}},
				"m2": {"name": "m2", "tool_call": true,
				"limit": {"context": 100000, "output": 4096}}}}}
	}`, extraCfg, srv.URL+"/v1")
	if err := os.WriteFile(filepath.Join(work, "intellexor.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}

	i := New(work)
	s := &session.Session{ProjectID: store.ProjectID(work), Directory: work, Title: "last model test"}
	if err := i.Mgr.Create(s); err != nil {
		t.Fatal(err)
	}
	return i, s
}

func lastUserModel(t *testing.T, i *Instance, s *session.Session) session.UserModel {
	t.Helper()
	msgs, err := i.Mgr.LoadMessages(s)
	if err != nil {
		t.Fatal(err)
	}
	for j := len(msgs) - 1; j >= 0; j-- {
		if u, ok := msgs[j].Info.(session.UserMessage); ok {
			return u.Model
		}
	}
	t.Fatal("no user message recorded")
	return session.UserModel{}
}

// A composer pick must be recorded globally and a fresh session prompted
// without a model must run on it — including its thinking level — instead
// of the config default or an arbitrary provider.
func TestLastSelectedModelReusedByNewSession(t *testing.T) {
	i, s := lastModelTestInstance(t, "")

	sel := &ModelSel{ProviderID: "test", ModelID: "m2"}
	in := textInput("pick m2")
	in.Model = sel
	in.Variant = "high"
	in.UserPick = true
	if _, err := i.Prompt(s, in); err != nil {
		t.Fatal(err)
	}
	if p, m, v, ok := LastSelectedModel(); !ok || p != "test" || m != "m2" || v != "high" {
		t.Fatalf("LastSelectedModel = %q/%q/%q ok=%v, want test/m2/high", p, m, v, ok)
	}

	// a brand-new session, prompted with no model at all
	s2 := &session.Session{ProjectID: s.ProjectID, Directory: i.Directory, Title: "fresh"}
	if err := i.Mgr.Create(s2); err != nil {
		t.Fatal(err)
	}
	if _, err := i.Prompt(s2, textInput("no model")); err != nil {
		t.Fatal(err)
	}
	if um := lastUserModel(t, i, s2); um.ProviderID != "test" || um.ModelID != "m2" || um.Variant != "high" {
		t.Fatalf("fresh session ran on %+v, want test/m2/high", um)
	}
}

// An agent's config model override wins over the global last-selected
// model; "auto" means "no override" and falls through to it.
func TestAgentModelOverridesLastSelected(t *testing.T) {
	i, s := lastModelTestInstance(t, `"agent": {"build": {"model": "test/m"}},`)

	sel := &ModelSel{ProviderID: "test", ModelID: "m2"}
	in := textInput("pick m2")
	in.Model = sel
	in.UserPick = true
	if _, err := i.Prompt(s, in); err != nil {
		t.Fatal(err)
	}

	s2 := &session.Session{ProjectID: s.ProjectID, Directory: i.Directory, Title: "fresh"}
	if err := i.Mgr.Create(s2); err != nil {
		t.Fatal(err)
	}
	if _, err := i.Prompt(s2, textInput("no model")); err != nil {
		t.Fatal(err)
	}
	if um := lastUserModel(t, i, s2); um.ProviderID != "test" || um.ModelID != "m" {
		t.Fatalf("fresh session ran on %+v, want test/m (the agent override)", um)
	}
}

func TestAgentModelAutoFallsToLastSelected(t *testing.T) {
	i, s := lastModelTestInstance(t, `"agent": {"build": {"model": "auto"}},`)

	sel := &ModelSel{ProviderID: "test", ModelID: "m2"}
	in := textInput("pick m2")
	in.Model = sel
	in.UserPick = true
	if _, err := i.Prompt(s, in); err != nil {
		t.Fatal(err)
	}

	s2 := &session.Session{ProjectID: s.ProjectID, Directory: i.Directory, Title: "fresh"}
	if err := i.Mgr.Create(s2); err != nil {
		t.Fatal(err)
	}
	if _, err := i.Prompt(s2, textInput("no model")); err != nil {
		t.Fatal(err)
	}
	if um := lastUserModel(t, i, s2); um.ProviderID != "test" || um.ModelID != "m2" {
		t.Fatalf("fresh session ran on %+v, want test/m2 (agent model is auto)", um)
	}
}

// Server-injected prompts (cards, cron, alarms, subagents — anything
// without UserPick) run on the model they are given but must never
// overwrite the global last-selected state.
func TestInjectedPromptDoesNotRecordLastModel(t *testing.T) {
	i, s := lastModelTestInstance(t, "")

	in := textInput("injected")
	in.Model = &ModelSel{ProviderID: "test", ModelID: "m2"}
	if _, err := i.Prompt(s, in); err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok := LastSelectedModel(); ok {
		t.Fatal("a server-injected prompt must not record the global last-selected model")
	}
}

// defaultModelSel — the pin used by card starts and cron runs — must
// resolve to the global last-selected model with its variant, falling back
// to the first connected provider when nothing is recorded.
func TestDefaultModelSelPrefersLastSelected(t *testing.T) {
	i, _ := lastModelTestInstance(t, "")

	sel, variant := defaultModelSel(i.Directory)
	if sel == nil || sel.ProviderID != "test" || sel.ModelID != "m" || variant != "" {
		t.Fatalf("defaultModelSel with nothing recorded = %+v/%q, want test/m", sel, variant)
	}

	recordLastModel("test", "m2", "high")
	sel, variant = defaultModelSel(i.Directory)
	if sel == nil || sel.ProviderID != "test" || sel.ModelID != "m2" || variant != "high" {
		t.Fatalf("defaultModelSel after a pick = %+v/%q, want test/m2/high", sel, variant)
	}
}

// The subagent path: a child session prompted without a model resolves to
// the global last-selected model (the parent agent has none configured).
func TestSubagentRunsOnLastSelectedModel(t *testing.T) {
	i, s := lastModelTestInstance(t, "")

	sel := &ModelSel{ProviderID: "test", ModelID: "m2"}
	in := textInput("pick m2")
	in.Model = sel
	in.UserPick = true
	if _, err := i.Prompt(s, in); err != nil {
		t.Fatal(err)
	}

	_, childID, err := i.runSubagent(context.Background(), s, "build", tool.SubagentInput{
		Description:  "explore",
		Prompt:       "look around",
		SubagentType: "general",
	})
	if err != nil {
		t.Fatal(err)
	}
	child, err := i.Mgr.Find(childID)
	if err != nil {
		t.Fatal(err)
	}
	if um := lastUserModel(t, i, child); um.ProviderID != "test" || um.ModelID != "m2" {
		t.Fatalf("subagent ran on %+v, want test/m2 (global last-selected)", um)
	}
}
