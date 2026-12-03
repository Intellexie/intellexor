package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

type ModelCfg struct {
	ID          string         `json:"id,omitempty"`
	Name        string         `json:"name,omitempty"`
	Cost        *CostCfg       `json:"cost,omitempty"`
	Limit       *LimitCfg      `json:"limit,omitempty"`
	ToolCall    *bool          `json:"tool_call,omitempty"`
	Reasoning   *bool          `json:"reasoning,omitempty"`
	Attachment  *bool          `json:"attachment,omitempty"`
	Temperature *bool          `json:"temperature,omitempty"`
	Options     map[string]any `json:"options,omitempty"`
	Modalities  map[string]any `json:"modalities,omitempty"`
}

type CostCfg struct {
	Input      *float64 `json:"input,omitempty"`
	Output     *float64 `json:"output,omitempty"`
	CacheRead  *float64 `json:"cache_read,omitempty"`
	CacheWrite *float64 `json:"cache_write,omitempty"`
}

type LimitCfg struct {
	Context *float64 `json:"context,omitempty"`
	Output  *float64 `json:"output,omitempty"`
}

type ProviderCfg struct {
	Name    string                    `json:"name,omitempty"`
	Npm     string                    `json:"npm,omitempty"`
	API     string                    `json:"api,omitempty"`
	Env     []string                  `json:"env,omitempty"`
	Options map[string]any            `json:"options,omitempty"`
	Models  map[string]map[string]any `json:"models,omitempty"`
}

type Info struct {
	Schema            string                 `json:"$schema,omitempty"`
	PermissionRules   []Rule                 `json:"-"`
	Shell             string                 `json:"shell,omitempty"`
	LogLevel          string                 `json:"logLevel,omitempty"`
	Model             string                 `json:"model,omitempty"`
	SmallModel        string                 `json:"small_model,omitempty"`
	Username          string                 `json:"username,omitempty"`
	Autoshare         *bool                  `json:"autoshare,omitempty"`
	Autoupdate        *bool                  `json:"autoupdate,omitempty"`
	DisabledProviders []string               `json:"disabled_providers,omitempty"`
	EnabledProviders  []string               `json:"enabled_providers,omitempty"`
	Instructions      []string               `json:"instructions,omitempty"`
	Provider          map[string]ProviderCfg `json:"provider,omitempty"`
	Permission        map[string]any         `json:"permission,omitempty"`
	Compaction        *CompactionCfg         `json:"compaction,omitempty"`
	ToolOutput        *ToolOutputCfg         `json:"tool_output,omitempty"`
	Worktree          *WorktreeCfg           `json:"worktree,omitempty"`
	Board             *BoardCfg              `json:"board,omitempty"`
	DisabledTools     []string               `json:"disabled_tools,omitempty"`
	Commands          map[string]CommandCfg  `json:"commands,omitempty"`
	Agent             map[string]AgentCfg    `json:"agent,omitempty"`
	SubagentDepth     *int                   `json:"subagent_depth,omitempty"`
	MCP               map[string]any         `json:"mcp,omitempty"`
	Share             string                 `json:"share,omitempty"`
	Extra             map[string]any         `json:"-"`
}

// MCPServerCfg is one entry of the "mcp" config section, compatible with
// opencode config files: either a "local" server (spawned over stdio) or a
// "remote" one (streamable HTTP). Both the legacy opencode "enabled" flag and
// the newer "disabled" flag are accepted; a server is on unless explicitly
// turned off.
type MCPServerCfg struct {
	Type string `json:"type"`
	// local
	Command     []string          `json:"command,omitempty"`
	Environment map[string]string `json:"environment,omitempty"`
	Cwd         string            `json:"cwd,omitempty"`
	// remote
	URL     string            `json:"url,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	// common
	Enabled  *bool `json:"enabled,omitempty"`
	Disabled *bool `json:"disabled,omitempty"`
}

// On reports whether the server should be connected. Both spellings are
// honored: legacy opencode "enabled": false and the newer "disabled": true.
func (m MCPServerCfg) On() bool {
	if m.Disabled != nil && *m.Disabled {
		return false
	}
	if m.Enabled != nil && !*m.Enabled {
		return false
	}
	return true
}

// MCPServers decodes the raw "mcp" section into typed server configs.
// Entries that do not decode (e.g. opencode-only shapes) are skipped so one
// bad entry cannot take down the rest.
func (i *Info) MCPServers() map[string]MCPServerCfg {
	out := map[string]MCPServerCfg{}
	for name, raw := range i.MCP {
		b, err := json.Marshal(raw)
		if err != nil {
			continue
		}
		var cfg MCPServerCfg
		if err := json.Unmarshal(b, &cfg); err != nil {
			continue
		}
		if cfg.Type == "" {
			if cfg.URL != "" {
				cfg.Type = "remote"
			} else if len(cfg.Command) > 0 {
				cfg.Type = "local"
			}
		}
		out[name] = cfg
	}
	return out
}

type CompactionCfg struct {
	Auto     *bool    `json:"auto,omitempty"`
	Reserved *float64 `json:"reserved,omitempty"`
}

type ToolOutputCfg struct {
	MaxLines *int `json:"max_lines,omitempty"`
	MaxBytes *int `json:"max_bytes,omitempty"`
}

// WorktreeCfg configures optional per-session git worktree isolation. When
// enabled, board cards (and task subagents) run in a fresh git worktree on
// their own branch instead of the shared working directory, so several can
// work in parallel without touching each other's files.
type WorktreeCfg struct {
	// Enabled turns isolation on by default for every card and task
	// subagent. Individual cards can still opt in via their isolate flag
	// even when this is false.
	Enabled *bool `json:"enabled,omitempty"`
	// Dir is where worktrees are created. Relative paths resolve against
	// the repository root; the default ".intellexor/worktrees" keeps the
	// worktree inside the repo (excluded via .git/info/exclude) so project
	// config and AGENTS.md resolve identically.
	Dir string `json:"dir,omitempty"`
	// Base is the ref new worktrees branch from. Empty means the repo's
	// current HEAD.
	Base string `json:"base,omitempty"`
}

// BoardCfg configures the kanban board's automation: how many cards may run
// at once, and the review stage that inspects a card's work before it counts
// as done.
type BoardCfg struct {
	// MaxRunning caps how many cards are started automatically at once
	// (dependency triggers). 0 means unlimited; manual starts are never
	// capped.
	MaxRunning *int `json:"max_running,omitempty"`
	// ReviewAgent is the agent that reviews a card's changes when the card
	// is moved to the review column. Empty disables the automatic review
	// run (the review column itself stays active).
	ReviewAgent string `json:"review_agent,omitempty"`
	// AutoReview turns the automatic review run on/off (default on, when a
	// ReviewAgent is set).
	AutoReview *bool `json:"auto_review,omitempty"`
}

// ReviewAgentOrDefault returns the configured review agent, defaulting to
// the built-in "review" agent.
func (b *BoardCfg) ReviewAgentOrDefault() string {
	if b != nil && b.ReviewAgent != "" {
		return b.ReviewAgent
	}
	return "review"
}

// AutoReviewOn reports whether the review agent should run automatically
// when a card is moved to review (default true).
func (b *BoardCfg) AutoReviewOn() bool {
	if b == nil || b.AutoReview == nil {
		return true
	}
	return *b.AutoReview
}

// MaxRunningOrZero returns the automatic-start concurrency cap (0 =
// unlimited).
func (b *BoardCfg) MaxRunningOrZero() int {
	if b == nil || b.MaxRunning == nil {
		return 0
	}
	return *b.MaxRunning
}

type CommandCfg struct {
	Description string `json:"description,omitempty"`
	Template    string `json:"template,omitempty"`
	Agent       string `json:"agent,omitempty"`
	Model       string `json:"model,omitempty"`
	Subtask     *bool  `json:"subtask,omitempty"`
}

type AgentCfg struct {
	Description string `json:"description,omitempty"`
	Model       string `json:"model,omitempty"`
	Prompt      string `json:"prompt,omitempty"`
	Mode        string `json:"mode,omitempty"`
	// Order positions the agent in listings (GET /agent, the composer
	// dropdown and Tab cycling). Lower runs first; agents without an order
	// sort after the built-ins (which use 0,10,20,…).
	Order       *int            `json:"order,omitempty"`
	Temperature *float64        `json:"temperature,omitempty"`
	TopP        *float64        `json:"top_p,omitempty"`
	Permission  map[string]any  `json:"permission,omitempty"`
	Steps       *int            `json:"steps,omitempty"`
	Hidden      *bool           `json:"hidden,omitempty"`
	Color       string          `json:"color,omitempty"`
	Tools       map[string]bool `json:"tools,omitempty"`
}

// Permission rules from config (opencode format)
type Rule struct {
	Permission string `json:"permission"`
	Pattern    string `json:"pattern"`
	Action     string `json:"action"`
}

func ParsePermission(m map[string]any) []Rule {
	var rules []Rule
	for perm, v := range m {
		switch t := v.(type) {
		case string:
			rules = append(rules, Rule{Permission: perm, Pattern: "*", Action: t})
		case map[string]any:
			for pattern, action := range t {
				if s, ok := action.(string); ok {
					rules = append(rules, Rule{Permission: perm, Pattern: pattern, Action: s})
				}
			}
		}
	}
	return rules
}

// ---- jsonc ----

func StripJSONC(src string) string {
	var out strings.Builder
	inStr := false
	inLine := false
	inBlock := false
	for i := 0; i < len(src); i++ {
		c := src[i]
		if inLine {
			if c == '\n' {
				inLine = false
				out.WriteByte(c)
			}
			continue
		}
		if inBlock {
			if c == '*' && i+1 < len(src) && src[i+1] == '/' {
				inBlock = false
				i++
			}
			continue
		}
		if inStr {
			out.WriteByte(c)
			if c == '\\' && i+1 < len(src) {
				i++
				out.WriteByte(src[i])
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		if c == '"' {
			inStr = true
			out.WriteByte(c)
			continue
		}
		if c == '/' && i+1 < len(src) {
			if src[i+1] == '/' {
				inLine = true
				i++
				continue
			}
			if src[i+1] == '*' {
				inBlock = true
				i++
				continue
			}
		}
		out.WriteByte(c)
	}
	// strip trailing commas
	s := out.String()
	var clean strings.Builder
	inStr = false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			clean.WriteByte(c)
			if c == '\\' && i+1 < len(s) {
				i++
				clean.WriteByte(s[i])
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		if c == '"' {
			inStr = true
			clean.WriteByte(c)
			continue
		}
		if c == ',' {
			j := i + 1
			for j < len(s) && (s[j] == ' ' || s[j] == '\t' || s[j] == '\n' || s[j] == '\r') {
				j++
			}
			if j < len(s) && (s[j] == '}' || s[j] == ']') {
				continue
			}
		}
		clean.WriteByte(c)
	}
	return clean.String()
}

func LoadFile(path string) (*Info, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	src := StripJSONC(string(b))
	var info Info
	if err := json.Unmarshal([]byte(src), &info); err != nil {
		// opencode accepts shapes the typed struct does not (string command
		// shorthand, string instructions, string permission, …). Dropping the
		// whole file over one such value would hide every provider, model and
		// agent it defines — decode leniently instead, skipping only the
		// unsupported keys.
		info, err = lenientDecode(path, src, err)
		if err != nil {
			return nil, err
		}
	}
	var extra map[string]any
	_ = json.Unmarshal([]byte(StripJSONC(string(b))), &extra)
	info.Extra = extra
	info.PermissionRules = ParsePermissionOrdered(string(b))
	return &info, nil
}

// normalizeLenient coerces opencode's lenient config shapes into the typed
// ones in-place so they keep working instead of being skipped:
//   - "commands": {"name": "template string"} → {"name": {"template": …}}
//   - "instructions": "file" → ["file"]
func normalizeLenient(raw map[string]any) {
	if cmds, ok := raw["commands"].(map[string]any); ok {
		for k, v := range cmds {
			if s, ok := v.(string); ok {
				cmds[k] = map[string]any{"template": s}
			}
		}
	}
	if s, ok := raw["instructions"].(string); ok {
		raw["instructions"] = []string{s}
	}
}

// lenientDecode decodes a config file the typed struct rejected. Known
// lenient shapes are coerced first; if the file still does not decode, it is
// decoded key by key and only the unsupported keys are dropped (with a
// deduplicated warning). origErr is returned when the source is not even
// valid JSON, so genuine syntax errors keep their message.
func lenientDecode(path, src string, origErr error) (Info, error) {
	var raw map[string]any
	if err := json.Unmarshal([]byte(src), &raw); err != nil {
		return Info{}, origErr
	}
	normalizeLenient(raw)
	b, mErr := json.Marshal(raw)
	if mErr == nil {
		var info Info
		if json.Unmarshal(b, &info) == nil {
			return info, nil
		}
	}
	// Still failing: decode one key at a time so a single poison value
	// cannot take the rest of the file down with it.
	out := Info{Provider: map[string]ProviderCfg{}, Agent: map[string]AgentCfg{}, Commands: map[string]CommandCfg{}}
	var perKey map[string]json.RawMessage
	if mErr != nil || json.Unmarshal(b, &perKey) != nil {
		return Info{}, origErr
	}
	for k, v := range perKey {
		one, err := json.Marshal(map[string]json.RawMessage{k: v})
		if err != nil {
			continue
		}
		var partial Info
		if json.Unmarshal(one, &partial) != nil {
			warnLoadFailure(path, fmt.Errorf("unsupported value for %q (key skipped)", k))
			continue
		}
		merge(&out, &partial)
	}
	return out, nil
}

// ParsePermissionOrdered converts the "permission" config section into rules
// preserving JSON key order (opencode is last-match-wins, so order matters:
// write "*" first, specific patterns after).
func ParsePermissionOrdered(src string) []Rule {
	dec := json.NewDecoder(strings.NewReader(StripJSONC(src)))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil
	}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil
		}
		key := keyTok.(string)
		if key != "permission" {
			var v any
			_ = dec.Decode(&v)
			continue
		}
		valTok, err := dec.Token()
		if err != nil {
			return nil
		}
		if s, ok := valTok.(string); ok {
			return []Rule{{Permission: key, Pattern: "*", Action: s}}
		}
		if d, ok := valTok.(json.Delim); !ok || d != '{' {
			return nil
		}
		var rules []Rule
		for dec.More() {
			toolTok, err := dec.Token()
			if err != nil {
				return rules
			}
			tool := toolTok.(string)
			t2, err := dec.Token()
			if err != nil {
				return rules
			}
			if s, ok := t2.(string); ok {
				rules = append(rules, Rule{Permission: tool, Pattern: "*", Action: s})
				continue
			}
			if d, ok := t2.(json.Delim); ok && d == '{' {
				for dec.More() {
					patTok, err := dec.Token()
					if err != nil {
						break
					}
					if d, ok := patTok.(json.Delim); ok && d == '}' {
						break
					}
					pattern, ok := patTok.(string)
					if !ok {
						break
					}
					var action any
					if err := dec.Decode(&action); err != nil {
						break
					}
					if a, ok := action.(string); ok {
						rules = append(rules, Rule{Permission: tool, Pattern: pattern, Action: a})
					}
				}
				if t3, err := dec.Token(); err != nil {
					return rules
				} else if _, ok := t3.(json.Delim); !ok {
					return rules
				}
			}
		}
		if _, err := dec.Token(); err != nil { // consume closing '}'
			return rules
		}
		return rules
	}
	return nil
}

var mu sync.Mutex
var globalCache *Info
var globalKey string

// warned tracks config files whose load failure was already reported, so a
// broken file is printed once instead of on every re-read (Project() runs on
// each merge).
var warnedMu sync.Mutex
var warned = map[string]string{}

// warnLoadFailure prints a warning for a config file that exists but failed
// to load. Missing candidate paths are expected and stay silent.
func warnLoadFailure(path string, err error) {
	if _, statErr := os.Stat(path); statErr != nil {
		return
	}
	msg := err.Error()
	warnedMu.Lock()
	defer warnedMu.Unlock()
	if warned[path] == msg {
		return
	}
	warned[path] = msg
	fmt.Fprintf(os.Stderr, "config: ignoring %s: %v\n", path, err)
}

// Global config: ~/.config/intellexor/opencode.json | intellexor.json, plus legacy opencode dirs
func configDirOf() string {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "intellexor")
}

// globalCandidatesOverride, when non-nil, replaces the discovered global
// candidate paths. Tests set it (SetGlobalCandidatesForTest) so the machine's
// own config files cannot leak into test runs.
var globalCandidatesOverride []string

// SetGlobalCandidatesForTest overrides the global config candidate paths.
// Pass nil to restore the discovered defaults.
func SetGlobalCandidatesForTest(paths []string) {
	globalCandidatesOverride = paths
	InvalidateGlobal()
}

// globalCandidatePaths returns the global config file paths in merge order
// (later candidates override earlier ones).
func globalCandidatePaths() []string {
	if globalCandidatesOverride != nil {
		return globalCandidatesOverride
	}
	home, _ := os.UserHomeDir()
	candidates := []string{}
	if home != "" {
		configBase := filepath.Join(home, ".config")
		if v := os.Getenv("XDG_CONFIG_HOME"); v != "" {
			configBase = v
		}
		candidates = append(candidates,
			filepath.Join(configDirOf(), "intellexor.json"),
			filepath.Join(configDirOf(), "opencode.json"),
			filepath.Join(configBase, "opencode", "opencode.json"),
			filepath.Join(home, "opencode.json"),
			// container convention: config mounted at /app (docker alias)
			"/app/intellexor.json",
			"/app/opencode.json",
		)
	}
	return candidates
}

// GlobalCandidates exposes the global config paths in merge order for tooling
// that needs to show or target the individual files.
func GlobalCandidates() []string { return globalCandidatePaths() }

func Global() *Info {
	mu.Lock()
	defer mu.Unlock()
	candidates := globalCandidatePaths()
	key := strings.Join(candidates, "|")
	if globalCache != nil && globalKey == key {
		return globalCache
	}
	merged := &Info{Provider: map[string]ProviderCfg{}, Agent: map[string]AgentCfg{}, Commands: map[string]CommandCfg{}}
	for _, c := range candidates {
		if info, err := LoadFile(c); err == nil {
			merge(merged, info)
		} else {
			warnLoadFailure(c, err)
		}
	}
	globalCache = merged
	globalKey = key
	return merged
}

func InvalidateGlobal() {
	mu.Lock()
	globalCache = nil
	mu.Unlock()
}

// ProjectFiles returns the project config files that apply to dir, ordered
// the way Project merges them: root-most first, closest to dir last (closer
// files override parents), and within one directory intellexor.json after
// opencode.json. Only existing regular files are returned.
func ProjectFiles(dir string) []string {
	var levels [][]string // per directory level, merge-ordered
	cur := dir
	for {
		var level []string
		for _, name := range []string{"intellexor.json", "intellexor.jsonc", "opencode.json", "opencode.jsonc"} {
			p := filepath.Join(cur, name)
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				level = append(level, p)
			}
		}
		// within a level the last name in the search list wins, so reverse
		for i, j := 0, len(level)-1; i < j; i, j = i+1, j-1 {
			level[i], level[j] = level[j], level[i]
		}
		// prepend so the root-most level ends up first in the chain
		levels = append([][]string{level}, levels...)
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	var out []string
	for _, l := range levels {
		out = append(out, l...)
	}
	return out
}

// Project config: <dir>/opencode.json(.c) / intellexor.json(.c), merged upward to root
func Project(dir string) *Info {
	out := &Info{Provider: map[string]ProviderCfg{}, Agent: map[string]AgentCfg{}, Commands: map[string]CommandCfg{}}
	for _, p := range ProjectFiles(dir) {
		if info, err := LoadFile(p); err == nil {
			merge(out, info)
		} else {
			warnLoadFailure(p, err)
		}
	}
	return out
}

// Merged global + project config for a directory
func Merge(dir string) *Info {
	out := &Info{Provider: map[string]ProviderCfg{}, Agent: map[string]AgentCfg{}, Commands: map[string]CommandCfg{}}
	merge(out, Global())
	merge(out, Project(dir))
	return out
}

func merge(dst, src *Info) {
	if src.Model != "" {
		dst.Model = src.Model
	}
	if src.SmallModel != "" {
		dst.SmallModel = src.SmallModel
	}
	if src.Shell != "" {
		dst.Shell = src.Shell
	}
	if src.Username != "" {
		dst.Username = src.Username
	}
	if src.Autoshare != nil {
		dst.Autoshare = src.Autoshare
	}
	if src.Autoupdate != nil {
		dst.Autoupdate = src.Autoupdate
	}
	if src.SubagentDepth != nil {
		dst.SubagentDepth = src.SubagentDepth
	}
	if src.Share != "" {
		dst.Share = src.Share
	}
	if len(src.PermissionRules) > 0 {
		dst.PermissionRules = append(dst.PermissionRules, src.PermissionRules...)
	}
	if len(src.Instructions) > 0 {
		dst.Instructions = append(dst.Instructions, src.Instructions...)
	}
	if len(src.DisabledProviders) > 0 {
		dst.DisabledProviders = append(dst.DisabledProviders, src.DisabledProviders...)
	}
	if len(src.EnabledProviders) > 0 {
		dst.EnabledProviders = append(dst.EnabledProviders, src.EnabledProviders...)
	}
	if len(src.DisabledTools) > 0 {
		dst.DisabledTools = append(dst.DisabledTools, src.DisabledTools...)
	}
	if src.Compaction != nil {
		dst.Compaction = src.Compaction
	}
	if src.ToolOutput != nil {
		dst.ToolOutput = src.ToolOutput
	}
	if src.Worktree != nil {
		if dst.Worktree == nil {
			dst.Worktree = &WorktreeCfg{}
		}
		if src.Worktree.Enabled != nil {
			dst.Worktree.Enabled = src.Worktree.Enabled
		}
		if src.Worktree.Dir != "" {
			dst.Worktree.Dir = src.Worktree.Dir
		}
		if src.Worktree.Base != "" {
			dst.Worktree.Base = src.Worktree.Base
		}
	}
	if src.Board != nil {
		if dst.Board == nil {
			dst.Board = &BoardCfg{}
		}
		if src.Board.MaxRunning != nil {
			dst.Board.MaxRunning = src.Board.MaxRunning
		}
		if src.Board.ReviewAgent != "" {
			dst.Board.ReviewAgent = src.Board.ReviewAgent
		}
		if src.Board.AutoReview != nil {
			dst.Board.AutoReview = src.Board.AutoReview
		}
	}
	for k, v := range src.Permission {
		if dst.Permission == nil {
			dst.Permission = map[string]any{}
		}
		dst.Permission[k] = v
	}
	for k, v := range src.Provider {
		dst.Provider[k] = v
	}
	for k, v := range src.Agent {
		dst.Agent[k] = v
	}
	for k, v := range src.Commands {
		dst.Commands[k] = v
	}
	for k, v := range src.MCP {
		if dst.MCP == nil {
			dst.MCP = map[string]any{}
		}
		dst.MCP[k] = v
	}
	for k, v := range src.Extra {
		if dst.Extra == nil {
			dst.Extra = map[string]any{}
		}
		dst.Extra[k] = v
	}
}
