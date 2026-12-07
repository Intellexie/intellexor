package provider

import (
	"encoding/json"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// OpenAI-compatible endpoints are fronted by many different engines —
// llama.cpp, vLLM, LM Studio, Ollama, SGLang, TensorRT-LLM, TGI, … — and each
// engine's chat template decides which thinking parameters it accepts. Several
// templates reject unknown reasoning_effort levels with a 400 (llama.cpp:
// `reasoning_effort "medium" is not supported by the chat template, supported
// levels: low, high, xhigh`), so the effort level must be adapted to the
// backend instead of guessed.
//
// This mirrors opencode's approach: reasoning support is *declared or
// discovered*, never invented.
//   - Declared: a model's config may carry `reasoning: {"effort": [...]}`
//     (opencode models.dev v2 shape) listing the levels the template accepts.
//   - Discovered: the serving engine is identified by probing `/v1/models`
//     (the entries' `owned_by` names the engine, exactly like opencode's local
//     provider plugins), and engines that publish their chat-template
//     capabilities are asked for the exact supported levels — llama.cpp's
//     `/props` reports `chat_template_caps.reasoning_effort_levels`, probed
//     from the template itself.
//
// The probe is cached per base URL, so the cost is a couple of fast GETs once
// per TTL window; endpoints that report no known engine simply yield no
// levels and the request passes through unclamped (the reactive 400 fallback
// in openai.go then learns the levels from the rejection instead).

const (
	backendLlamaCPP = "llamacpp"
	backendVLLM     = "vllm"
	backendLMStudio = "lmstudio"
	backendOllama   = "ollama"
	backendSGLang   = "sglang"
	backendTensorRT = "tensorrt"
	backendTGI      = "tgi"
)

type probeResult struct {
	Backend string
	// Efforts are the reasoning_effort levels the backend's loaded chat
	// template accepts (llama.cpp only; empty when the engine does not
	// report them).
	Efforts []string
}

type probeEntry struct {
	result  probeResult
	expires time.Time
}

const (
	probeSuccessTTL = 5 * time.Minute
	probeFailureTTL = 1 * time.Minute
	probeTimeout    = 2 * time.Second
)

var (
	probeMu    sync.Mutex
	probeCache = map[string]probeEntry{}
)

// backendFromOwnedBy maps a /v1/models entry's owned_by value onto a backend
// name. llama.cpp serves "llamacpp", vLLM "vllm", LM Studio "lmstudio";
// Ollama uses the model's namespace ("library", a HF user, …) so it is matched
// loosely, and so are the NVIDIA/TGI spellings.
func backendFromOwnedBy(owned string) string {
	o := strings.ToLower(strings.TrimSpace(owned))
	switch {
	case o == "llamacpp" || o == "llama.cpp":
		return backendLlamaCPP
	case o == "vllm":
		return backendVLLM
	case o == "lmstudio":
		return backendLMStudio
	case strings.Contains(o, "ollama") || o == "library": // ollama serves its models' namespace
		return backendOllama
	case o == "sglang":
		return backendSGLang
	case strings.Contains(o, "tensorrt") || strings.Contains(o, "trt"):
		return backendTensorRT
	case strings.Contains(o, "huggingface") || strings.Contains(o, "text-generation-inference") || o == "tgi":
		return backendTGI
	}
	return ""
}

// probeBackend identifies the engine behind baseURL and, for llama.cpp, reads
// the chat template's supported effort levels. Results are cached per base
// URL (successes for probeSuccessTTL, failures — e.g. the server still
// loading — for the shorter probeFailureTTL so a coming-up engine is retried).
func probeBackend(baseURL string, headers map[string]string, apiKey string) probeResult {
	key := strings.TrimRight(baseURL, "/")
	probeMu.Lock()
	if e, ok := probeCache[key]; ok && time.Now().Before(e.expires) {
		probeMu.Unlock()
		return e.result
	}
	probeMu.Unlock()

	res := fetchProbe(key, headers, apiKey)

	ttl := probeSuccessTTL
	if res.Backend == "" {
		ttl = probeFailureTTL
	}
	probeMu.Lock()
	probeCache[key] = probeEntry{result: res, expires: time.Now().Add(ttl)}
	probeMu.Unlock()
	return res
}

func fetchProbe(base string, headers map[string]string, apiKey string) probeResult {
	client := &http.Client{Timeout: probeTimeout}
	get := func(path string) (map[string]any, bool) {
		req, err := http.NewRequest(http.MethodGet, base+path, nil)
		if err != nil {
			return nil, false
		}
		req.Header.Set("Accept", "application/json")
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, false
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, false
		}
		var m map[string]any
		if json.NewDecoder(resp.Body).Decode(&m) != nil {
			return nil, false
		}
		return m, true
	}

	res := probeResult{}
	// /v1/models: every OpenAI-compatible server has it, and the entries'
	// owned_by names the engine.
	if m, ok := get("/v1/models"); ok {
		if data, ok := m["data"].([]any); ok {
			for _, d := range data {
				entry, ok := d.(map[string]any)
				if !ok {
					continue
				}
				if owned, ok := entry["owned_by"].(string); ok {
					if b := backendFromOwnedBy(owned); b != "" {
						res.Backend = b
						break
					}
				}
			}
		}
	}
	if res.Backend != backendLlamaCPP {
		return res
	}
	// llama.cpp publishes the chat template's capabilities — including the
	// exact reasoning_effort levels it accepts — on /props.
	if m, ok := get("/props"); ok {
		if caps, ok := m["chat_template_caps"].(map[string]any); ok {
			if levels, ok := caps["reasoning_effort_levels"].([]any); ok {
				for _, l := range levels {
					if s, ok := l.(string); ok && s != "" {
						res.Efforts = append(res.Efforts, s)
					}
				}
			}
		}
	}
	return res
}

// supportedEfforts returns the reasoning_effort levels the target is known to
// accept: the model's declared config levels first, then the engine probe.
// nil means unknown — the request passes through unclamped (and the reactive
// 400 fallback in openai.go learns the levels from the rejection instead).
func (c *Client) supportedEfforts(req Request) []string {
	if c.Resolved == nil || c.Resolved.Protocol != "openai" {
		return nil
	}
	if m, err := c.Resolved.GetModel(req.Model); err == nil && len(m.Efforts) > 0 {
		return m.Efforts
	}
	return probeBackend(c.Resolved.BaseURL, c.Resolved.Headers, c.Resolved.APIKey).Efforts
}

// cacheEfforts records effort levels learned from a backend's own rejection
// message ("… supported levels: low, high, xhigh") so later requests clamp
// without needing the probe to have identified the engine.
func cacheEfforts(baseURL string, levels []string) {
	key := strings.TrimRight(baseURL, "/")
	if key == "" || len(levels) == 0 {
		return
	}
	probeMu.Lock()
	prev := probeCache[key].result
	probeCache[key] = probeEntry{
		result:  probeResult{Backend: prev.Backend, Efforts: levels},
		expires: time.Now().Add(probeSuccessTTL),
	}
	probeMu.Unlock()
}

// supportedLevelsRe extracts the accepted levels from a chat-template
// rejection. Matches llama.cpp's "reasoning_effort \"x\" is not supported by
// the chat template, supported levels: low, high, xhigh" and the same
// phrasing other engines use.
var supportedLevelsRe = regexp.MustCompile(`(?i)supported levels?:\s*([a-z0-9_,\s]+)`)

func parseSupportedLevels(body string) []string {
	m := supportedLevelsRe.FindStringSubmatch(body)
	if m == nil {
		return nil
	}
	var out []string
	for _, s := range strings.Split(m[1], ",") {
		if s = strings.TrimSpace(strings.ToLower(s)); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// effortRank orders the effort levels the way engines use them (llama.cpp
// probes candidates in exactly this order).
var effortRank = map[string]int{"minimal": 0, "low": 1, "medium": 2, "high": 3, "xhigh": 4, "max": 5}

// clampEffort maps a requested effort onto the levels the backend actually
// accepts. An exact match passes through (covering non-canonical template
// labels too); otherwise the closest level by rank wins, ties resolving
// upward — more thinking beats a 400 or less thinking. An empty request
// (provider default) picks the middle of the supported list, which keeps the
// historical "medium" default for [low medium high] and lands on "high" for
// llama.cpp's gpt-oss-style [low high xhigh].
func clampEffort(requested string, supported []string) string {
	if len(supported) == 0 {
		return openaiEffort(requested)
	}
	ranked := append([]string(nil), supported...)
	sort.SliceStable(ranked, func(i, j int) bool {
		return effortRank[ranked[i]] < effortRank[ranked[j]]
	})
	for _, s := range ranked {
		if s == requested {
			return requested
		}
	}
	if requested == "" {
		return ranked[len(ranked)/2]
	}
	target, ok := effortRank[requested]
	if !ok {
		return ranked[len(ranked)/2]
	}
	best := ""
	bestDist := -1
	for _, s := range ranked {
		r, ok := effortRank[s]
		if !ok {
			continue
		}
		d := r - target
		if d < 0 {
			d = -d
		}
		if bestDist == -1 || d < bestDist || (d == bestDist && r > effortRank[best]) {
			best, bestDist = s, d
		}
	}
	if best == "" {
		// supported levels are all non-canonical labels: keep the request
		return openaiEffort(requested)
	}
	return best
}
