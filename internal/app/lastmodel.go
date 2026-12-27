package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"

	"github.com/Intellexie/intellexor/internal/store"
)

// The globally last-selected model: the provider/model/thinking-level the
// user last picked in a composer, persisted app-wide (across sessions,
// projects, board cards, cron runs and subagents). Whenever a run needs a
// model and neither an explicit selection, the session's persisted model nor
// the agent's own config override names one, this is used — so a new session
// never lands on an arbitrary provider default, but on what the user last
// chose. Server-injected prompts (cards, cron, alarms, subagents) never
// record here: only an explicit user pick updates the state.
//
// Stored as one small JSON file in the data dir; read through on every
// access (no cache) so concurrent instances and tests always see the
// current value.

var lastModelMu sync.Mutex

type lastModelState struct {
	ProviderID string `json:"providerID"`
	ModelID    string `json:"modelID"`
	Variant    string `json:"variant,omitempty"`
}

func lastModelPath() string {
	return filepath.Join(store.DataDir(), "last-model.json")
}

// recordLastModel persists the user's model pick. No-op without a complete
// provider/model pair.
func recordLastModel(providerID, modelID, variant string) {
	if providerID == "" || modelID == "" {
		return
	}
	lastModelMu.Lock()
	defer lastModelMu.Unlock()
	b, err := json.Marshal(lastModelState{ProviderID: providerID, ModelID: modelID, Variant: variant})
	if err != nil {
		return
	}
	path := lastModelPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return
	}
	_ = os.Rename(tmp, path)
}

// LastSelectedModel returns the globally last-selected provider/model plus
// its thinking-effort variant; ok is false when nothing was recorded yet.
func LastSelectedModel() (providerID, modelID, variant string, ok bool) {
	lastModelMu.Lock()
	defer lastModelMu.Unlock()
	return readLastModel()
}

func readLastModel() (string, string, string, bool) {
	b, err := os.ReadFile(lastModelPath())
	if err != nil {
		return "", "", "", false
	}
	var st lastModelState
	if err := json.Unmarshal(b, &st); err != nil || st.ProviderID == "" || st.ModelID == "" {
		return "", "", "", false
	}
	return st.ProviderID, st.ModelID, st.Variant, true
}
