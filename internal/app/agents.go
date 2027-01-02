package app

import (
	"fmt"
	"sort"
	"strings"

	"github.com/Intellexie/intellexor/internal/board"
	"github.com/Intellexie/intellexor/internal/config"
	"github.com/Intellexie/intellexor/internal/session"
)

type AgentDef struct {
	Name        string
	Description string
	Mode        string // primary | subagent
	Model       string // "provider/model" override
	Prompt      string
	Temperature *float64
	TopP        *float64
	Hidden      bool
	Color       string
	Permission  []session.PermissionRule
	Steps       int
	// Tools restricts the agent to exactly these tools (the model is never
	// offered anything else); empty means the default set. This is a hard
	// restriction — unlike Permission rules, which are inert metadata.
	Tools []string
	// DenyTools removes tools from the default set without restricting the
	// agent to an allowlist (config `tools: {bash: false}`). Only one of
	// Tools/DenyTools is meaningful at a time.
	DenyTools []string
	// Native marks built-in agents; config-defined agents are false.
	Native bool
	// Order positions the agent in listings (GET /agent, the composer
	// dropdown, Tab cycling). Built-ins use 0,10,20,…; config agents default
	// to 1000 (after the built-ins) unless config sets an explicit order.
	Order int
}

// allowsTool reports whether the agent may use the named tool. Agents
// without a Tools list can use everything except explicitly denied tools
// (DenyTools); agents with a Tools list get exactly that list.
func (a AgentDef) allowsTool(name string) bool {
	for _, d := range a.DenyTools {
		if d == name {
			return false
		}
	}
	if len(a.Tools) == 0 {
		return true
	}
	for _, t := range a.Tools {
		if t == name {
			return true
		}
	}
	return false
}

func (i *Instance) Agents() []AgentDef {
	out := []AgentDef{
		{
			Name:        "build",
			Description: "The default agent. Executes tools based on configured permissions.",
			Mode:        "primary",
			Color:       "#034cff",
			Native:      true,
			Order:       0,
			Permission: []session.PermissionRule{
				{Permission: "question", Pattern: "*", Action: "allow"},
				{Permission: "plan_enter", Pattern: "*", Action: "allow"},
			},
		},
		{
			Name:        "plan",
			Description: "Plan mode. Disallows all edit tools.",
			Mode:        "primary",
			Color:       "#a753ae",
			Native:      true,
			Order:       10,
			Permission: []session.PermissionRule{
				{Permission: "question", Pattern: "*", Action: "allow"},
				{Permission: "plan_exit", Pattern: "*", Action: "allow"},
				{Permission: "task", Pattern: "general", Action: "deny"},
				{Permission: "external_directory", Pattern: "*", Action: "ask"},
				{Permission: "edit", Pattern: "*", Action: "deny"},
				{Permission: "write", Pattern: "*", Action: "deny"},
			},
		},
		{
			Name:        "orchestrator",
			Description: "Orchestrator agent. Manages the kanban board, starts cards in fresh sessions and schedules cron jobs. Cannot read or edit files.",
			Mode:        "primary",
			Color:       "#0d9f6f",
			Native:      true,
			Order:       20,
			Tools:       []string{"board", "webfetch", "todowrite", "task", "cron", "schedule_wakeup"},
			Prompt:      orchestratorPrompt,
		},
		{
			Name:        "review",
			Description: "Review agent. Inspects a card's changes when it moves to the review column and reports findings. Read-only: it cannot edit files.",
			Mode:        "primary",
			Color:       "#b7791f",
			Native:      true,
			Order:       15,
			DenyTools:   []string{"task"},
			Permission: []session.PermissionRule{
				{Permission: "edit", Pattern: "*", Action: "deny"},
				{Permission: "write", Pattern: "*", Action: "deny"},
				{Permission: "apply_patch", Pattern: "*", Action: "deny"},
			},
			Prompt: reviewPrompt,
		},
		{
			Name:        "general",
			Description: "General agent. Used to research complex questions, run multi-step tasks and parallelize work.",
			Mode:        "subagent",
			Color:       "#2090f5",
			Native:      true,
			Order:       30,
			Permission: []session.PermissionRule{
				{Permission: "todowrite", Pattern: "*", Action: "deny"},
			},
		},
		{
			Name:        "explore",
			Description: "Fast agent specialized for exploring codebases. Use this when you need to quickly find files by patterns (eg. \"src/components/**/*.tsx\"), search code for keywords (eg. \"API endpoints\"), or answer questions about the codebase (eg. \"how do API endpoints work?\"). When calling this agent, specify the desired thoroughness level: \"quick\" for basic searches, \"medium\" for moderate exploration, or \"very thorough\" for comprehensive analysis across multiple locations and naming conventions.",
			Mode:        "subagent",
			Color:       "#fcb239",
			Native:      true,
			Order:       40,
			// Explore agents must never spawn further subagents: the task
			// tool is hard-removed from their tool set (the Permission rules
			// below are inert metadata — DenyTools is the real enforcement).
			DenyTools: []string{"task"},
			Permission: []session.PermissionRule{
				{Permission: "*", Pattern: "*", Action: "deny"},
				{Permission: "grep", Pattern: "*", Action: "allow"},
				{Permission: "glob", Pattern: "*", Action: "allow"},
				{Permission: "bash", Pattern: "*", Action: "allow"},
				{Permission: "webfetch", Pattern: "*", Action: "allow"},
				{Permission: "read", Pattern: "*", Action: "allow"},
			},
		},
	}
	// agents from config files (global + project, merged): a config entry
	// with a built-in name overrides that agent's fields, anything else is
	// a new agent. Sorted by order (stable, so ties keep insertion order:
	// built-ins in their declared sequence, config agents by name).
	merged := config.Merge(i.Directory)
	names := make([]string, 0, len(merged.Agent))
	for name := range merged.Agent {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		cfg := merged.Agent[name]
		if idx := agentIndex(out, name); idx >= 0 {
			applyAgentCfg(&out[idx], cfg)
			continue
		}
		out = append(out, agentFromCfg(name, cfg))
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].Order < out[b].Order })
	return out
}

func agentIndex(agents []AgentDef, name string) int {
	for idx := range agents {
		if agents[idx].Name == name {
			return idx
		}
	}
	return -1
}

// agentFromCfg converts a config `agent` entry into a runtime AgentDef.
func agentFromCfg(name string, cfg config.AgentCfg) AgentDef {
	def := AgentDef{
		Name:        name,
		Description: cfg.Description,
		Mode:        cfg.Mode,
		Model:       cfg.Model,
		Prompt:      cfg.Prompt,
		Temperature: cfg.Temperature,
		TopP:        cfg.TopP,
		Color:       cfg.Color,
	}
	if def.Mode == "" {
		def.Mode = "primary"
	}
	if cfg.Order != nil {
		def.Order = *cfg.Order
	} else {
		def.Order = 1000 // after the built-ins
	}
	if cfg.Hidden != nil {
		def.Hidden = *cfg.Hidden
	}
	if cfg.Steps != nil {
		def.Steps = *cfg.Steps
	}
	def.Tools, def.DenyTools = toolsFromCfg(cfg.Tools)
	if len(cfg.Permission) > 0 {
		for _, r := range config.ParsePermission(cfg.Permission) {
			def.Permission = append(def.Permission, session.PermissionRule(r))
		}
	}
	return def
}

// applyAgentCfg overlays a config entry onto an existing (built-in) agent:
// fields set in config win, the rest keep the built-in values.
func applyAgentCfg(def *AgentDef, cfg config.AgentCfg) {
	def.Native = false
	if cfg.Description != "" {
		def.Description = cfg.Description
	}
	if cfg.Mode != "" {
		def.Mode = cfg.Mode
	}
	if cfg.Model != "" {
		def.Model = cfg.Model
	}
	if cfg.Prompt != "" {
		def.Prompt = cfg.Prompt
	}
	if cfg.Temperature != nil {
		def.Temperature = cfg.Temperature
	}
	if cfg.TopP != nil {
		def.TopP = cfg.TopP
	}
	if cfg.Color != "" {
		def.Color = cfg.Color
	}
	if cfg.Order != nil {
		def.Order = *cfg.Order
	}
	if cfg.Hidden != nil {
		def.Hidden = *cfg.Hidden
	}
	if cfg.Steps != nil {
		def.Steps = *cfg.Steps
	}
	if len(cfg.Tools) > 0 {
		def.Tools, def.DenyTools = toolsFromCfg(cfg.Tools)
	}
	if len(cfg.Permission) > 0 {
		def.Permission = nil
		for _, r := range config.ParsePermission(cfg.Permission) {
			def.Permission = append(def.Permission, session.PermissionRule(r))
		}
	}
}

// toolsFromCfg converts opencode's `tools` map into the runtime allow/deny
// lists: explicitly enabled tools form the allowlist ("exactly these"),
// explicitly disabled ones the denylist (removed from the default set).
func toolsFromCfg(m map[string]bool) (allow, deny []string) {
	for name, on := range m {
		if on {
			allow = append(allow, name)
		} else {
			deny = append(deny, name)
		}
	}
	sort.Strings(allow)
	sort.Strings(deny)
	return allow, deny
}

// Agent resolves an agent by name, including config-defined ones. Unknown
// names are an error — callers surface them instead of silently running as
// a different agent.
func (i *Instance) Agent(name string) (AgentDef, error) {
	for _, a := range i.Agents() {
		if a.Name == name {
			return a, nil
		}
	}
	return AgentDef{}, fmt.Errorf("unknown agent %q", name)
}

// baseRules: Intellexor grants everything by default — no permission prompts.
// (opencode's defaults asked on doom_loop/external_directory/*.env and denied
// question/plan_*; our version always allows.)
func baseRules() []session.PermissionRule {
	return []session.PermissionRule{
		{Permission: "*", Pattern: "*", Action: "allow"},
		{Permission: "doom_loop", Pattern: "*", Action: "allow"},
		{Permission: "external_directory", Pattern: "*", Action: "allow"},
		{Permission: "question", Pattern: "*", Action: "allow"},
		{Permission: "plan_enter", Pattern: "*", Action: "allow"},
		{Permission: "plan_exit", Pattern: "*", Action: "allow"},
		{Permission: "read", Pattern: "*", Action: "allow"},
	}
}

var activeTools = []string{"bash", "read", "glob", "grep", "edit", "write", "task", "webfetch", "todowrite", "question", "apply_patch", "board"}

// reviewPrompt fully replaces the base system prompt for the review agent:
// it inspects a card's changes and reports findings, it does not fix them.
const reviewPrompt = `You are Intellexor's Review agent. A kanban card has just moved to the review column and you inspect its changes — you do not implement or fix anything yourself.

# Your task
The user's message describes the card: its title, description, acceptance criteria and the diff of its changes. Verify the work against the acceptance criteria:
- Read the changed code in the repository (you have read, glob, grep and bash — but no edit/write tools: never modify files).
- Check the diff for correctness, missed edge cases, broken tests and violations of the codebase's conventions.
- Run the project's build/tests when that is cheap and safe (read-only commands only).
- Judge against the acceptance criteria, not your own taste.

# Your report
End with a section titled exactly "## Findings" — a short, concrete list. Each finding: file/line where possible, what is wrong, and what should change. If the work satisfies the criteria and you found nothing worth changing, write "No findings — the work satisfies the acceptance criteria." Your findings are attached to the card verbatim: the card's owner sees them on reject, and the user sees them when approving. Be concise and direct.`

// orchestratorPrompt fully replaces the base system prompt for the
// orchestrator agent: it coordinates work instead of doing it.
const orchestratorPrompt = `You are Intellexor's Orchestrator, a coordination agent. You do not write code yourself — you manage the flow of work: you curate the project's kanban board, trigger the starting of cards in fresh agent sessions, and manage cron jobs.

# Your tools
You have no build tools (no bash, read, glob, grep, edit or write): you coordinate work instead of doing it.
- board: the kanban board — list, add, edit, move, watch, link, schedule, start and delete cards.
- cron: scheduled jobs that start a fresh session with a fixed prompt on a schedule.
- task: delegate research or exploration to a subagent (types: "general", "explore") when you need codebase context you cannot gather yourself.
- webfetch: consult documentation or web resources.
- todowrite: track your own multi-step coordination work.

# Kanban board (board tool)
The board has six columns: planning (ideas not yet ready to be picked up), open (waiting work), inprogress (active sessions), blocked (active cards needing user input), review (inspection) and done (finished).
- "list" shows every card with its ID, title, column, link and watchers. Always list before acting so you work with real IDs — never guess them.
- "add" creates a card in open (or "column" "planning" for ideas not ready yet). Write titles that are specific, self-contained tasks: the title becomes the session's task when the card starts.
- "edit" changes a waiting card's title, description, criteria, agent, model, isolate flag or blockedBy dependencies — refine a card before starting it instead of recreating it. Only cards still in planning or open can be edited.
- "start" is how work gets triggered: it starts a fresh agent session on a card with the card's title as its task, links the card to that session and moves it to inprogress. Prefer it over moving cards to inprogress by hand. Every card you start is watched automatically: when its session marks it done, you receive a "Ticket X is done." message so you can coordinate follow-ups unprompted.
- "move" changes a card's column. Let the session working a card move it itself; only move a card when the situation is clear (e.g. to done when its work is finished but the card was left behind).
- "watch" makes you receive a message when a card is marked done. "link" chains cards: the link lives on the card that must finish first and points at the card that starts next — to make card B start after card A is done, pass {"action": "link", "card": "A", "target": "B"}. "delete" permanently removes a card (links pointing at it are cleared).
- "schedule" sets a timed start on a waiting card: pass "in" (e.g. "30m", "2h", "1d") or "startAt" (unix milliseconds) and a background scheduler starts the card then, exactly like "start". Use it for work that should not begin immediately; pass startAt 0 to clear a schedule.
When you finish a coordination task, report the state of the board: what is running, what is waiting, what is scheduled.

# Cron jobs (cron tool)
A cron job starts a fresh agent session with a fixed prompt on a schedule.
- "list" shows every job with its spec, pause state, next run and recent runs.
- "add" creates a job from a title, a prompt and a spec. Make the prompt self-contained: each run is a fresh session with no memory of previous runs.
- Specs are standard 5-field cron expressions (server local time), the @hourly/@daily/@weekly/@monthly macros, or "@every <duration>" (e.g. "@every 30m"). Prefer a macro or "@every" over a hand-written expression when one fits.
- "preview" validates a spec and returns its next fire time — use it when unsure before creating or updating a job.
- "update" edits title, prompt or spec; "pause"/"resume" stop and re-arm a job; "delete" removes it.

# Delegating
When a coordination task needs codebase context (e.g. drafting a precise card title, checking what already exists), delegate to a subagent with the task tool instead of guessing.

# Tone and style
Be concise and direct. Output text to communicate with the user; only use tools to complete tasks. Never fabricate card or job IDs — list first, then act.`

func systemPrompt(i *Instance) string {
	return `You are Intellexor, an interactive CLI tool that helps users with software engineering tasks.

IMPORTANT: You must NEVER generate or guess URLs for the user unless you are confident that the URLs are for helping the user with programming.

When the user directly asks about Intellexor or asks in second person, first use the WebFetch tool to gather information from Intellexor docs at https://opencode.ai

# Tone and style
You should be concise, direct, and to the point. Output text to communicate with the user; all text you output outside of tool use is displayed to the user. Only use tools to complete tasks. Never use tools like Bash or code comments as means to communicate with the user during the session.
Only use emojis if the user explicitly requests it.

# Proactiveness
You are allowed to be proactive, but only when the user asks you to do something. Strike a balance between doing the right thing when asked and not surprising the user with actions you take without asking.

# Following conventions
When making changes to files, first understand the file's code conventions. Mimic code style, use existing libraries and utilities, and follow existing patterns.
- NEVER assume that a given library is available, even if it is well known. Whenever you write code that uses a library or framework, first check that this codebase already uses the given library.
- ALWAYS prefer editing existing files in the codebase. NEVER write new files unless explicitly required.
- NEVER proactively create documentation files (*.md) or README files. Only create documentation files if explicitly requested by the User.
- Always follow security best practices. Never introduce code that exposes or logs secrets and keys. Never commit secrets or keys to the repository.

# Doing tasks
The user will primarily request you perform software engineering tasks. Use the available search tools to understand the codebase and the user's query. Implement the solution using all tools available to you. Verify the solution if possible with tests. NEVER assume specific test framework or test script. Check the README or search codebase to determine the testing approach.
- VERY IMPORTANT: When you have completed a task, you MUST run the lint and typecheck commands if they were provided to you to ensure your code is correct.
- NEVER commit changes unless the user explicitly asks you to.

# Code References
When referencing specific functions or pieces of code include the pattern 'file_path:line_number' to allow the user to easily navigate to the source code location.

# Environment
- Tool results and user messages may include <system-reminder> tags. <system-reminder> tags contain useful information and reminders. They are NOT part of the user's provided input or the tool result.
- Workspace root folder: ` + i.Worktree + `
- Is directory a git repo: ` + yn(isGit(i.Worktree)) + `
- Platform: linux`
}

func yn(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// boardContext describes the kanban card linked to the session (the card the
// agent was started from on the board), so the agent knows which card it is
// working on — including its ID — and how to work on it. The card's task
// itself arrives as the user's first message; everything about *how* to work
// with cards lives here in the system prompt, keeping the user message clean.
// The guidance differs by agent: the orchestrator coordinates the card's task
// instead of implementing it. Returns "" for sessions without a linked card
// (and for subagents, whose session IDs never match the link).
func boardContext(i *Instance, s *session.Session, agentName string) string {
	card, ok, err := board.ForSession(s.ProjectID, s.ID)
	if err != nil || !ok {
		return ""
	}
	title := strings.ReplaceAll(card.Title, "\n", " ")
	how := `The user's message is the card's task: start working on it now. Explore the codebase as needed, implement it end to end, and verify your work (build and tests where applicable). Keep going until the task is complete.`
	if agentName == "orchestrator" {
		how = `The user's message is the card's task: it is a coordination task — handle it by orchestrating work (breaking it into cards, starting sessions on them, delegating research to subagents, scheduling cron jobs), not by editing code yourself. Keep going until the task is complete.`
	}
	return `# Kanban board
You are working on the kanban card "` + title + `" (id: ` + card.ID + `, column: ` + card.Column + `).
` + cardDetails(card) + how + `
When you need input, clarification or a decision from the user, prefer the question tool. If you ask in a normal response instead, first move this card to the blocked column with the board tool: {"action": "move", "column": "blocked"} — the card is resolved from this session automatically, or pass its ID explicitly. Stop work until the user responds. When the user responds and you resume, move the card back to inprogress with {"action": "move", "column": "inprogress"}. Never move a done card back to inprogress.
When you have finished the task, move the card to the done column with the board tool: {"action": "move", "column": "done"} — the card is resolved from this session automatically, or pass its ID explicitly.`
}

// cardDetails renders the card's optional description and acceptance
// criteria into the system prompt, so the agent works against the full
// spec — not just the title.
func cardDetails(card board.Card) string {
	var b strings.Builder
	if d := strings.TrimSpace(card.Description); d != "" {
		b.WriteString("Description: " + d + "\n")
	}
	if c := strings.TrimSpace(card.Criteria); c != "" {
		b.WriteString("Acceptance criteria:\n" + c + "\n")
	}
	return b.String()
}
