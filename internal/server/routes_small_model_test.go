package server

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Intellexie/intellexor/internal/store"
)

// PUT /config/small-model writes the top-level "small_model" key into the
// chosen config file, GET /config/entries reports the merged value, and
// DELETE removes the key again.
func TestSmallModelConfigRoundTrip(t *testing.T) {
	t.Setenv("INTELLEXOR_DATA", t.TempDir())
	store.ResetDataDirForTest()

	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "intellexor.json")
	if err := os.WriteFile(cfgFile, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := New(dir, "test")
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)

	// unknown config files are rejected
	code, body := doReq(t, "PUT", ts.URL+"/config/small-model", `{"file": "/tmp/nope.json", "model": "a/b"}`)
	if code != 400 {
		t.Fatalf("unknown file: status %d: %s", code, body)
	}

	// empty model is rejected
	code, body = doReq(t, "PUT", ts.URL+"/config/small-model", `{"file": "`+cfgFile+`", "model": ""}`)
	if code != 400 {
		t.Fatalf("empty model: status %d: %s", code, body)
	}

	// setting the key writes it and exposes it via /config/entries
	code, body = doReq(t, "PUT", ts.URL+"/config/small-model", `{"file": "`+cfgFile+`", "model": "prov/small"}`)
	if code != 200 {
		t.Fatalf("PUT /config/small-model: status %d: %s", code, body)
	}
	b, err := os.ReadFile(cfgFile)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("written config is not valid JSON: %v", err)
	}
	if doc["small_model"] != "prov/small" {
		t.Fatalf("small_model not written: %s", b)
	}

	code, body = doReq(t, "GET", ts.URL+"/config/entries", "")
	if code != 200 {
		t.Fatalf("GET /config/entries: status %d: %s", code, body)
	}
	if !strings.Contains(string(body), `"small_model":"prov/small"`) {
		t.Fatalf("small_model missing from /config/entries: %s", body)
	}

	// deleting the key removes it again
	code, body = doReq(t, "DELETE", ts.URL+"/config/small-model?file="+cfgFile, "")
	if code != 200 {
		t.Fatalf("DELETE /config/small-model: status %d: %s", code, body)
	}
	b, err = os.ReadFile(cfgFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "small_model") {
		t.Fatalf("small_model not removed: %s", b)
	}
}
