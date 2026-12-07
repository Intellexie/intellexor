package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

func TestBackendFromOwnedBy(t *testing.T) {
	for owned, want := range map[string]string{
		"llamacpp":                  backendLlamaCPP,
		"llama.cpp":                 backendLlamaCPP,
		"vllm":                      backendVLLM,
		"lmstudio":                  backendLMStudio,
		"ollama":                    backendOllama,
		"library":                   backendOllama, // ollama serves its namespace
		"sglang":                    backendSGLang,
		"tensorrt_llm":              backendTensorRT,
		"nvidia":                    "", // nvidia's hosted API is not a local engine
		"huggingface":               backendTGI,
		"text-generation-inference": backendTGI,
		"system":                    "", // openai
		"":                          "",
	} {
		if got := backendFromOwnedBy(owned); got != want {
			t.Errorf("backendFromOwnedBy(%q) = %q, want %q", owned, got, want)
		}
	}
}

func TestClampEffort(t *testing.T) {
	xy := []string{"low", "high", "xhigh"} // llama.cpp gpt-oss-style template
	for _, tc := range []struct {
		requested string
		supported []string
		want      string
	}{
		{"", xy, "high"},       // provider default: middle of the supported list
		{"medium", xy, "high"}, // the 400 from the bug report: medium → nearest, tie up
		{"low", xy, "low"},
		{"high", xy, "high"},
		{"minimal", xy, "low"},
		{"", []string{"low", "medium", "high"}, "medium"}, // historical default preserved
		{"medium", []string{"low", "medium", "high"}, "medium"},
		{"high", []string{"low", "medium", "high"}, "high"},
		{"minimal", []string{"low", "medium", "high"}, "low"},
		{"medium", []string{"low", "high"}, "high"},          // tie between low/high resolves up
		{"medium", []string{"xhigh", "low", "high"}, "high"}, // unsorted input is ranked first
		{"medium", []string{"low", "high", "max"}, "high"},
		{"", nil, "medium"}, // unknown levels: legacy passthrough
		{"bogus", nil, "medium"},
		{"high", nil, "high"},
		// non-canonical template labels pass through on exact match
		{"medium", []string{"low", "medium", "high", "xhigh"}, "medium"},
	} {
		if got := clampEffort(tc.requested, tc.supported); got != tc.want {
			t.Errorf("clampEffort(%q, %v) = %q, want %q", tc.requested, tc.supported, got, tc.want)
		}
	}
}

func TestMergeModelReasoningObject(t *testing.T) {
	models := map[string]Model{}
	mergeModel(models, "m", map[string]any{
		"reasoning": map[string]any{
			"supported": true,
			"effort":    []any{"low", "high", "xhigh"},
		},
	})
	m := models["m"]
	if !m.Reasoning {
		t.Fatal("reasoning object must enable reasoning")
	}
	if fmt.Sprint(m.Efforts) != "[low high xhigh]" {
		t.Fatalf("efforts not parsed: %v", m.Efforts)
	}

	models = map[string]Model{}
	mergeModel(models, "m", map[string]any{"reasoning": map[string]any{"supported": false}})
	if models["m"].Reasoning {
		t.Fatal("supported:false must disable reasoning")
	}

	// legacy boolean keeps working
	models = map[string]Model{}
	mergeModel(models, "m", map[string]any{"reasoning": true})
	if !models["m"].Reasoning || len(models["m"].Efforts) != 0 {
		t.Fatal("legacy boolean reasoning broken")
	}
}

// The full path from the bug report: a llama.cpp server whose chat template
// only accepts low/high/xhigh must receive a clamped reasoning_effort instead
// of the default "medium" (which 400s), and the levels must come from
// /v1/models (owned_by) + /props (chat_template_caps).
func TestStreamOpenAIClampsEffortToBackendLevels(t *testing.T) {
	var mu sync.Mutex
	var efforts []string

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"id": "gpt-oss-20b", "owned_by": "llamacpp"}},
			})
		case "/props":
			json.NewEncoder(w).Encode(map[string]any{
				"chat_template_caps": map[string]any{
					"reasoning_effort_levels": []string{"low", "high", "xhigh"},
				},
			})
		case "/chat/completions":
			var body struct {
				ReasoningEffort string `json:"reasoning_effort"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			efforts = append(efforts, body.ReasoningEffort)
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: %s\n\n", `{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`)
			fmt.Fprintf(w, "data: [DONE]\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	c := &Client{Resolved: &Resolved{
		ID: "test", Protocol: "openai", BaseURL: ts.URL,
		Models: map[string]Model{"gpt-oss-20b": {ID: "gpt-oss-20b", Reasoning: true}},
	}}

	drain := func() {
		ch, err := c.Stream(context.Background(), Request{Model: "gpt-oss-20b", Reasoning: true, Effort: "medium"}, nil)
		if err != nil {
			t.Fatalf("Stream error: %v", err)
		}
		for ev := range ch {
			if ev.Type == "error" {
				t.Fatalf("stream error: %s", ev.Err.Message)
			}
		}
	}

	drain() // default probe happens here; medium must be clamped to high
	drain() // cached probe path must clamp too

	mu.Lock()
	defer mu.Unlock()
	if len(efforts) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(efforts))
	}
	for i, e := range efforts {
		if e != "high" {
			t.Errorf("request %d: reasoning_effort = %q, want high (clamped from medium)", i+1, e)
		}
	}
}

// Declared config levels win over the probe and must not trigger one.
func TestStreamOpenAIUsesDeclaredEfforts(t *testing.T) {
	var probed bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/chat/completions" {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: %s\n\n", `{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`)
			fmt.Fprintf(w, "data: [DONE]\n\n")
			return
		}
		probed = true // any /v1/models or /props hit means an unwanted probe
		http.NotFound(w, r)
	}))
	defer ts.Close()

	c := &Client{Resolved: &Resolved{
		ID: "test", Protocol: "openai", BaseURL: ts.URL,
		Models: map[string]Model{"m": {ID: "m", Reasoning: true, Efforts: []string{"low", "high", "xhigh"}}},
	}}
	ch, err := c.Stream(context.Background(), Request{Model: "m", Reasoning: true, Effort: "medium"}, nil)
	if err != nil {
		t.Fatalf("Stream error: %v", err)
	}
	for ev := range ch {
		if ev.Type == "error" {
			t.Fatalf("stream error: %s", ev.Err.Message)
		}
	}
	if probed {
		t.Fatal("declared efforts must skip the backend probe")
	}
}

// Reactive fallback: an engine the probe could not identify (or that was
// reached through a proxy) still gets a correct retry — the 400's own
// "supported levels: …" message is parsed, cached, and the request replayed
// with a clamped level.
func TestStreamOpenAIRetriesOnRejectedEffort(t *testing.T) {
	var mu sync.Mutex
	var efforts []string

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var body struct {
			ReasoningEffort string `json:"reasoning_effort"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		efforts = append(efforts, body.ReasoningEffort)
		mu.Unlock()
		if body.ReasoningEffort == "minimal" || body.ReasoningEffort == "medium" {
			// llama.cpp's exact rejection shape
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, `{"error":{"code":400,"message":"reasoning_effort %q is not supported by the chat template, supported levels: low, high, xhigh","type":"invalid_request_error"}}`, body.ReasoningEffort)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: %s\n\n", `{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`)
		fmt.Fprintf(w, "data: [DONE]\n\n")
	}))
	defer ts.Close()

	c := &Client{Resolved: &Resolved{
		ID: "test", Protocol: "openai", BaseURL: ts.URL,
		Models: map[string]Model{"m": {ID: "m", Reasoning: true}},
	}}

	drain := func() {
		ch, err := c.Stream(context.Background(), Request{Model: "m", Reasoning: true, Effort: "minimal"}, nil)
		if err != nil {
			t.Fatalf("Stream error: %v", err)
		}
		for ev := range ch {
			if ev.Type == "error" {
				t.Fatalf("stream error: %s", ev.Err.Message)
			}
		}
	}

	drain() // 400 → parse levels → retry with low
	drain() // cached levels: straight to low, no 400 round trip

	mu.Lock()
	defer mu.Unlock()
	if len(efforts) != 3 {
		t.Fatalf("expected minimal→400→low then low: got %v", efforts)
	}
	want := []string{"minimal", "low", "low"}
	for i, w := range want {
		if efforts[i] != w {
			t.Errorf("request %d: reasoning_effort = %q, want %q", i+1, efforts[i], w)
		}
	}
}

func TestParseSupportedLevels(t *testing.T) {
	body := `{"error":{"code":400,"message":"reasoning_effort \"minimal\" is not supported by the chat template, supported levels: low, high, xhigh","type":"invalid_request_error"}}`
	got := parseSupportedLevels(body)
	if fmt.Sprint(got) != "[low high xhigh]" {
		t.Fatalf("parseSupportedLevels = %v", got)
	}
	if parseSupportedLevels(`{"error":{"message":"unrelated"}}`) != nil {
		t.Fatal("unrelated 400 bodies must not yield levels")
	}
}
