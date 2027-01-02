# Intellexor API Documentation — UI Client Reference

**Audience:** an AI agent (or human) building a full UI client that talks to an Intellexor server. This document contains *everything* needed: the HTTP API, the SSE event stream, the ACP (Agent Client Protocol) JSON-RPC surface, all wire types, and the typical client flows.

**Source of truth:** the Go code in `internal/server`, `internal/acp`, `internal/app`, `internal/session`, `internal/board`, `internal/cron`, `internal/alarm`. This file must be updated whenever the API changes (see AGENTS.md).

---

## Table of contents

1. [Conventions](#1-conventions) — base URL, auth, directory routing, errors, CORS
2. [Wire types](#2-wire-types) — Session, Message, Part, Tokens, FileDiff, PermissionRequest
3. [HTTP API — Sessions](#3-http-api--sessions)
4. [HTTP API — Permissions & Questions](#4-http-api--permissions--questions)
5. [HTTP API — Kanban board](#5-http-api--kanban-board)
6. [HTTP API — Cron jobs](#6-http-api--cron-jobs)
7. [HTTP API — Alarms (wake-ups)](#7-http-api--alarms-wake-ups)
8. [HTTP API — Config, providers, auth](#8-http-api--config-providers-auth)
9. [HTTP API — Projects](#9-http-api--projects)
10. [HTTP API — Misc (path, vcs, files, agents, commands)](#10-http-api--misc)
11. [SSE event stream](#11-sse-event-stream) — full event catalog
12. [ACP protocol](#12-acp-protocol) — JSON-RPC 2.0 over the same port
13. [Typical client flows](#13-typical-client-flows)
14. [Endpoint quick reference](#14-endpoint-quick-reference)
15. [UI requirements & feature-parity spec](#15-ui-requirements--feature-parity-spec) — build a complete new UI from this

---

## 1. Conventions

### 1.1 Base URL & ports

- One binary serves **everything on one port** (default `4096`): the web UI, the HTTP API, and ACP. If 4096 is busy the server silently binds a random free port — **the URL the server prints at startup is the source of truth**.
- Default host `127.0.0.1`. Docker exposes `0.0.0.0:4096`.

### 1.2 Authentication

Auth is **disabled** unless the env var `OPENCODE_SERVER_PASSWORD` is set. When set, every request must present credentials one of two ways:

1. **HTTP Basic auth**: `Authorization: Basic base64(user:password)` — username defaults to `opencode` (override with `OPENCODE_SERVER_USERNAME`).
2. **Query token** (needed for `EventSource`, which cannot set headers): `?auth_token=<base64("user:password")>` — standard base64 of the `user:password` string.

Failure → `401` with header `www-authenticate: Basic realm="Secure Area"`, empty body.

### 1.3 Directory (instance) routing

The server keeps one `app.Instance` per working directory. Every instance-scoped route selects the directory via:

- `?directory=<abs path>` query param (wins), or
- `x-opencode-directory: <abs path>` header, or
- omitted → the server's default directory.

**Session-scoped routes** (`/session/{id}/...`) resolve the directory *from the session record itself*, so `?directory=` is effectively optional there. CORS allow-lists the headers `Content-Type, Authorization, x-opencode-directory, x-opencode-workspace`.

A non-empty `X-Timezone: <IANA name>` header on session routes is persisted on the session (used for cron/schedule display).

### 1.4 Response shapes

- **Success**: bare JSON (no envelope). Ack endpoints return the literal `true`, `[]`, `{}` or `null`.
- **Error**: `{ "name": "<string>", "data": { ... } }` with the HTTP status:

| Status | `name` | `data` |
|---|---|---|
| 400 | `BadRequest` | `{"message": "..."}` |
| 404 | `NotFoundError` | `{"message": "..."}` |
| 404 | `SessionNotFoundError` | `{"sessionID": "...", "message": "Session not found: <id>"}` |
| 500 | `NamedError.Unknown` | `{"message": "..."}` (e.g. share endpoints) |

- Empty/absent request bodies decode to the zero struct (no error). Malformed JSON → 400 `BadRequest`.
- `OPTIONS` on any route → `204`, empty. CORS: `Access-Control-Allow-Origin: *`.

### 1.5 Timestamp units — IMPORTANT

- Session/message/part/board/cron timestamps: **unix milliseconds**.
- Alarm `triggerAt`/`created`: **unix seconds** (legacy ms values are migrated on load).
- ACP `session/list` `updatedAt`: **unix seconds**.

---

## 2. Wire types

All types live in `internal/session/types.go` unless noted.

### 2.1 `Session`

```jsonc
{
  "id": "ses_...",              // string
  "slug": "abcd1234",           // 8-char string
  "projectID": "...",
  "directory": "/abs/path",
  "path": "...",                // optional
  "parentID": "ses_...",        // optional (subagent children)
  "title": "...",
  "version": "1.15.0",
  "agent": "build",             // optional
  "timezone": "Europe/Berlin",  // optional
  "model": {                    // optional ModelRef
    "id": "...", "providerID": "...", "variant": "..."
  },
  "cost": 0.0,
  "tokens": {                   // always present
    "input": 0.0, "output": 0.0, "reasoning": 0.0,
    "total": 0.0,                       // optional
    "cache": { "read": 0.0, "write": 0.0 }
  },
  "context": 0.0,               // optional — estimated context size
  "share": { "url": "..." },    // optional (unused in Intellexor)
  "metadata": {},               // optional map[string]any
  "time": {
    "created": 0, "updated": 0, // unix ms
    "compacting": 0,            // optional — set while compaction runs
    "archived": 0               // optional — archived timestamp
  },
  "permission": [               // optional rules (inert, opencode compat)
    { "permission": "...", "pattern": "...", "action": "..." }
  ],
  "summary": {                  // optional — last compaction summary
    "additions": 0, "deletions": 0, "files": 0,
    "diffs": [ { "file": "...", "patch": "...", "additions": 0, "deletions": 0, "status": "..." } ]
  },
  "revert": {                   // optional — active revert state
    "messageID": "...", "partID": "...", "snapshot": "...", "diff": "..."
  },
  "worktree": {                 // optional — set when the session runs in an isolated git worktree
    "branch": "itx/card-3",     // branch checked out in the worktree
    "path": "/repo/.intellexor/worktrees/card-3",
    "base": "main"              // ref the worktree was branched from
  }
}
```

### 2.2 Messages

`UserMessage`:

```jsonc
{
  "id": "msg_...", "sessionID": "ses_...", "role": "user",
  "time": { "created": 0 },
  "agent": "...", "model": { "providerID": "...", "modelID": "...", "variant": "..." },
  "format": <raw>,                       // optional
  "summary": { "title": "...", "body": "...", "diffs": [FileDiff] },  // optional
  "system": "...",                       // optional
  "tools": { "name": true }              // optional per-session tool overrides
}
```

`AssistantMessage`:

```jsonc
{
  "id": "msg_...", "sessionID": "ses_...", "role": "assistant",
  "parentID": "msg_...",
  "time": { "created": 0, "completed": 0 },
  "error": { "name": "...", "data": {} },  // optional NamedError, e.g. MessageAbortedError
  "modelID": "...", "providerID": "...", "mode": "...", "agent": "...",
  "path": { "cwd": "...", "root": "..." },
  "summary": true,          // optional bool — true on compaction summary messages
  "cost": 0.0,
  "tokens": { /* same Tokens shape */ },
  "structured": <raw>,      // optional
  "variant": "...",         // optional — per-message thinking-effort level the reply was
                            // generated with (minimal|low|medium|high aliases). Sent to the
                            // provider as reasoning_effort (OpenAI), budget_tokens
                            // (Anthropic, fraction of max_tokens) or thinkingBudget
                            // (Gemini); only for reasoning-capable models. Clamped to the
                            // model's supported levels when known (see provider.Model.efforts)
  "finish": "..."           // optional: "stop", "tool-calls", "error", ...
}
```

Messages are returned as `WithParts`:

```jsonc
{ "info": UserMessage | AssistantMessage, "parts": [Part] }   // discriminate by info.role
```

### 2.3 `Part` — one flat struct, fields per `type`

Common fields: `id`, `sessionID`, `messageID`, `type`.

| `type` | Extra fields |
|---|---|
| `text` | `text`, `synthetic?` (bool), `ignored?` (bool), `time {start, end?}`, `metadata?` |
| `reasoning` | same shape as `text` |
| `tool` | `callID`, `tool`, `state` (ToolState below) |
| `step-start` | `reason?` |
| `step-finish` | `reason?`, `snapshot?`, `cost?` (float), `tokens?` |
| `patch` | `hash`, `files: [string]` |
| `file` | `mime`, `filename`, `url` (data URI), `source?` (FileSource) |
| `agent` | `name` |
| `subtask` | `prompt`, `description`, `agent`, `model?` (ModelRef), `command?` |
| `retry` | `attempt` (int), `error` (NamedError) — emitted on provider retries, including app-level step retries after a mid-stream failure (connection reset/truncated SSE); the retried turn gets a fresh assistant message, the failed attempt stays in the transcript |
| `compaction` | `auto?` (bool), `overflow?` (bool), `tail_start_id?` |

`ToolState`:

```jsonc
{
  "status": "pending" | "running" | "completed" | "error",
  "input": {},          // optional map
  "raw": "...",         // optional
  "title": "...",       // optional
  "metadata": {},       // optional (e.g. {"output": "..."} for bash)
  "output": "...",      // optional (cleared when time.compacted is set)
  "error": "...",       // optional string, on status=error
  "time": { "start": 0, "end": 0, "compacted": 0 },
  "attachments": []     // optional
}
```

`FileSource`: `{ "type", "path"?, "text"?: {"value","start","end"}, "name"?, "kind"?, "range"?, "clientName"?, "uri"? }`.

### 2.4 Other shared types

- `FileDiff`: `{ "file": string, "patch": string, "additions": int, "deletions": int, "status"?: string }`
- `NamedError`: `{ "name": string, "data": map[string]any }` — e.g. `{"name":"APIError","data":{"message":"...","isRetryable":true,"statusCode":429}}`; `ProviderError` (`{"message"}`) when a prompt fails before it starts (no resolvable provider/model)
- `PermissionRequest` (from `GET /permission`): `{ "id", "sessionID", "permission", "patterns": [string], "metadata": {}, "always": [string], "tool"?: {"messageID","callID"} }`

---

## 3. HTTP API — Sessions

### 3.1 `GET /session` — list sessions

Query: `?directory=`, `?scope=project` (list sessions across all projects), `?roots=true` (omit sessions with a `parentID`).
**200**: array of `Session`, sorted by `time.updated` descending.

### 3.2 `POST /session` — create session

Body (all optional):

```jsonc
{
  "parentID": "ses_...",       // creates a child session
  "title": "...",              // default: "New session - <iso>" or "Child session - <iso>"
  "agent": "build",
  "model": { "id": "...", "providerID": "...", "variant": "..." },
  "metadata": {}
}
```

**200**: the created `Session`. Events: `session.created` + `session.updated`.

### 3.3 `GET /session/{sessionID}` — get session
**200**: `Session`. **404**: `SessionNotFoundError`.

### 3.4 `DELETE /session/{sessionID}` — delete session
Releases pending questions and aborts any running prompt, waits for its cleanup, then removes storage. Any board card still linked to the session is detached (its `sessionID`/`reviewSessionID` is cleared); a linked `inprogress`/`blocked` card returns to `open`, and a `board.updated` is broadcast. **200**: `true`. Event: `session.deleted`.

### 3.5 `PATCH /session/{sessionID}` — update session

Body (all optional):

```jsonc
{
  "title": "...",
  "metadata": {},
  "permission": [ { "permission": "...", "pattern": "...", "action": "..." } ],  // merged with existing
  "time": { "archived": 1700000000000 }   // archive (number); null is ignored
}
```

**200**: updated `Session`. Event: `session.updated`. Archiving with a nonzero timestamp releases pending questions, aborts and waits for the active run, and returns a linked `inprogress`/`blocked` card to `open` while retaining its historical session link. Restoring with `0` changes only the session flag; it does not reactivate the card. Title, metadata and permission changes in the same request are saved atomically with the archive flag.

### 3.6 `GET /session/{sessionID}/children`
**200**: array of `Session` with `parentID == id` (`[]` if none).

### 3.7 `GET /session/{sessionID}/todo`
**200**: array of todo objects (raw maps, typically `{content, status, priority}`). `[]` if none.

### 3.8 `DELETE /session/{sessionID}/todo`
**200**: `[]`. Event: `todo.updated` with `todos: []`.

### 3.9 `GET /session/{sessionID}/diff`
**200**: array of `FileDiff` — cumulative file changes made by the session. `[]` if none.

### 3.10 `GET /session/{sessionID}/message` — list messages

Query: `?limit=N` (optional; counts display units — user prompt = 1, each assistant text/reasoning/tool part = 1; whole messages are never split so the result may exceed the limit). Invalid `limit` → 400.
Query: `?before=<messageID>` (optional; lazy-history paging) — with `limit`, returns up to `limit` display units **strictly older** than that message (cursor is exclusive, result oldest-first). An **empty array means the beginning of the visible history has been reached** — stop paging. A cursor that does not resolve (never existed, reverted away, purged) also yields an empty array. `before` without `limit` returns everything older.
**200**: array of `WithParts`. Reverted messages (from `revert.messageID` onward) are excluded.

### 3.11 `DELETE /session/{sessionID}/message/{messageID}`
**200**: `true`. Event: `message.removed`.

### 3.12 `DELETE /session/{sessionID}/message/{messageID}/part/{partID}`
**200**: `true`. Event: `message.part.removed`.

### 3.13 `POST /session/{sessionID}/message` — blocking prompt

Body (`PromptInput`):

```jsonc
{
  "messageID": "msg_...",            // optional client-chosen id
  "model": { "providerID": "...", "modelID": "..." },
  "agent": "build",
  "noReply": false,
  "tools": { "bash": true },         // per-prompt tool overrides
  "system": "...",
  "variant": "...",                  // optional thinking-effort level for this message:
                                     // minimal|low|medium|high (aliases: min/none/off/0,
                                     // 1, default/normal/2, max/ultra/3; unknown/empty =
                                     // medium). Falls back to the session model's variant.
                                     // Only applied to reasoning-capable models; stamped on
                                     // the user and assistant messages
  "parts": [ { "type": "text", "text": "..." } ]   // REQUIRED, non-empty
}
```

Part objects are `Part`-shaped JSON; typical: `{"type":"text","text":"..."}` or `{"type":"file","mime":"image/png","url":"data:image/png;base64,...","filename":"..."}`.
**200**: `WithParts` — the final assistant message (blocks until the run completes). **400** if `parts` empty or the prompt fails.

**Model resolution** (both 3.13 and 3.14): an explicit `model` (or the session's persisted one) wins; else the agent's config `model` override (a value of `"auto"` counts as unset); else the **globally last-selected model** (`GET /provider`'s `last` — provider, model *and* thinking level, shared across all sessions, board cards, cron runs and subagents); else the config `model` key; else a deterministic provider pick. A prompt that carries an explicit `model`/`variant` from a client (i.e. a composer pick) updates the global last-selected state; server-injected prompts (cards, cron, alarms, subagents) never do.

### 3.14 `POST /session/{sessionID}/prompt_async` — async prompt

Same body as 3.13. **204 No Content**, empty body. Progress arrives via SSE (`message.part.delta`, `message.part.updated`, `message.updated`, `session.status`, `session.idle`). **This is the intended interactive flow.**

### 3.15 `POST /session/{sessionID}/abort`
Cancels the run and rejects pending permissions with reason `"Aborted"`. **200**: `true`.

### 3.15a `POST /session/{sessionID}/retry` — retry a failed turn

Body: `{ "messageID": "msg_..." }` (required — the failed assistant message, not the user message). **204 No Content**; progress arrives via SSE. **400** for a missing/unknown ID, a stale error card, an archived session, an already-running session, or an aborted or successful message. A retry may supersede a busy run only when every pending question belongs to that same current run generation; stale, untracked or mixed-run questions are rejected without dismissing questions or aborting work. If the superseded run rewrites its latest attempt as `MessageAbortedError` while unwinding, that expected rewrite is accepted only for the run being superseded.

Retries only the latest visible failed assistant attempt in the addressed session. This works in top-level and subagent sessions: for a subagent, only that child session is retried; the parent is not resumed, modified, or notified. The original user message, text, attachments, agent, model and thinking variant are preserved and the user message is not duplicated. A failed attempt without tool results is replaced so its partial output is not replayed. If it already completed tools, that attempt is retained and the next step resumes from its saved `tool_use`/`tool_result` pairs without executing those tools again; failed partial text is excluded from provider history. The web UI shows **Retry** on eligible latest error cards, including the subagent read-only view.

### 3.16 `GET /session/status`
Query: `?directory=`. **200**: `map[sessionID] → StatusInfo` — only *busy* sessions (`{}` when all idle). `StatusInfo` shapes: `{"type":"busy"}`, `{"type":"retry","attempt":1,"message":"...","next":<ms>}`, `{"type":"compact"}`.

### 3.17 `POST /session/{sessionID}/shell` — `!` shell mode

Body: `{ "command": "...", "agent": "..." }`. The command is prefixed with `!` and prompted.
**200**: last assistant `WithParts` (or `{"info":null,"parts":null}`).

### 3.18 `POST /session/{sessionID}/command` — slash commands

Body: `{ "command": "init", "arguments": "...", "agent": "...", "model": "..." }`.
Built-ins: `init` (guided AGENTS.md setup), `review` (review changes), `compact` (summarize session). Config-defined commands override built-ins. Template placeholders: `${path}`, `$ARGUMENTS`, `$1`..`$N`.
**200**: last assistant `WithParts`. Event: `command.executed` `{name, sessionID, arguments}` (after execution). **404** `Command not found: <name>`.

### 3.19 `POST /session/{sessionID}/summarize` — compact context now

Body: `{ "providerID": "...", "modelID": "..." }` (both optional). **200**: `WithParts` (the summary message). Also runs automatically when context overflows (see `compaction` config).

### 3.20 `POST /session/{sessionID}/init`
No-op stub. **200**: `true`.

### 3.21 `POST /session/{sessionID}/fork`

Body: `{ "messageID": "msg_..." }` (optional — forks whole visible history).
**200**: the new `Session` (new id/slug, title `"<title> (forked)"`, copies todo/diff/alarms). Event: `session.created`.

### 3.22 `GET /session/{sessionID}/export`

**200**: full export payload (also served as an attachment):

```jsonc
{
  "format": "intellexor.session", "version": 1, "exportedAt": 0,
  "session": Session,
  "messages": [ { "info": <message>, "parts": [Part] } ],
  "todos": <raw>, "diffs": <raw>,
  "alarms": [Alarm]
}
```

### 3.23 `POST /session/import`

Body: an export payload (3.22). `format` must be `""` or `"intellexor.session"`. Creates a brand-new session (new id, request's directory) with the full history.
**200**: the new `Session`. Events: `session.created`, `session.updated`.

### 3.24 `POST /session/{sessionID}/revert`

Body: `{ "messageID": "msg_..." }` (required), `partID` optional/unused.
Rewinds the conversation to that message: later messages are hidden (purged on next prompt) and their file changes are restored from per-message backups. **200**: updated `Session` (with `revert` set). Event: `session.updated`.

### 3.25 `POST /session/{sessionID}/unrevert`
Restores snapshot + hidden messages, clears `revert`. **200**: updated `Session`.

### 3.26 `POST|DELETE /session/{sessionID}/share`
Always **500** `{"name":"NamedError.Unknown","data":{"message":"sharing is not available in Intellexor"}}`.

### 3.27 `POST /session/{sessionID}/permissions/{permissionID}`

Body: `{ "response": "once" | "always" | "reject" }`. **200**: `true`. (Permissions are inert by default — see §4.)

### 3.28 `GET /session/{sessionID}/worktree/diff`

Diff of the session's isolated git worktree against its base ref (includes uncommitted changes). Same per-file shape as `GET /vcs/diff`: array of `{ "file", "patch", "additions", "deletions" }`. `?context=N` sets the unified context (default 3). **400** `"session is not running in a git worktree"` when the session has no `worktree`.

---

## 4. HTTP API — Permissions & Questions

### 4.1 Permissions (⚠ inert)

`GET /permission` → array of `PermissionRequest`. `POST /permission/{requestID}/reply` body `{"response":"once"|"always"|"reject"}` → `true`.

**Intellexor grants everything by default** — `permission.asked`/`permission.replied` events are never emitted in the default build and these endpoints exist only for opencode compatibility. A UI should not rely on them (but implementing the reply flow is harmless).

### 4.2 Questions (live — the `question` tool)

When the agent calls the `question` tool, the UI must answer:

- `GET /question` → **200**: array of pending requests:
  ```jsonc
  {
    "id": "que_...", "sessionID": "ses_...",
    "questions": [
      { "question": "...", "header": "...",
        "options": [ { "label": "...", "description": "..." } ],
        "multiple": false, "custom": false }
    ],
    "tool": { "messageID": "...", "callID": "..." }   // or null
  }
  ```
- `POST /question/{requestID}/reply` — body: `{ "answers": [["option label", ...], ...] }` (one array per question). **200**: `true`. Event: `question.replied`.
- `POST /question/{requestID}/reject` — no body. **200**: `true`. Event: `question.rejected`. Rejecting also **aborts the session run** (like `POST /session/{id}/abort`): the agent is blocked on the answer and must not resume with the refusal as a tool result.

The asking tool call blocks until reply/reject. On reply the agent continues with the answers; on reject the run is stopped. For a card-linked worker session, asking moves its active card to the `blocked` column; the final actual answer returns it to `inprogress`. Reject/abort leaves it blocked for explicit user resume. `GET /question` includes pending requests from all already-running instances of the current project (including isolated worktrees), and reply/reject routes resolve the instance that owns the request.

---

## 5. HTTP API — Kanban board

### 5.1 Data model — `Card`

```jsonc
{
  "id": "1",                    // plain number string; max+1, never repurposed
  "title": "...",               // also used as session title + prompt on start
  "column": "planning" | "open" | "inprogress" | "blocked" | "review" | "done",
  "order": 0,                   // position within column, ascending, always dense 0..n-1
  "created": 0,                 // unix ms
  "sessionID": "ses_...",       // optional — session working on the card
  "watchers": ["ses_..."],      // optional — sessions pinged when card is done
  "link": "2",                  // deprecated — migrated into the target's blockedBy on load
  "blockedBy": ["1"],           // optional — dependency: starts only once all blockers are done
  "startAt": 0,                 // optional — scheduled start, unix ms (waiting cards only: planning/open)
  "attachments": [              // optional — passed to the session prompt on start
    { "type": "file", "mime": "image/png", "url": "data:...", "filename": "..." }
  ],
  "isolate": true,              // optional — start the card's session in an isolated git worktree
  "branch": "itx/card-1",       // optional — worktree branch the running session uses
  "worktreePath": "/repo/.intellexor/worktrees/card-1",  // optional — worktree location
  "agent": "plan",              // optional — agent the card runs with ("" = build)
  "model": "provider/model",    // optional — model the card runs with ("" = default)
  "variant": "high",           // optional — thinking effort: minimal|low|medium|high|default ("" = provider default)
  "description": "...",         // optional — context beyond the title, sent to the agent
  "criteria": "...",            // optional — acceptance criteria, sent to the agent
  "findings": "...",            // optional — review agent's findings (review/done cards)
  "reviewSessionID": "ses_...", // optional — review session inspecting the card
  "status": "running",          // optional — "" idle | "running" | "waiting" | "error" | "blocked"
  "statusText": "...",          // optional — error/waiting detail
  "startedAt": 0,               // optional — last start, unix ms (elapsed time)
  "cost": 0.0,                  // optional — session cost snapshot
  "tokens": 0                   // optional — session total-token snapshot
}
```

Semantics:

- Cards are created **only in a waiting column** (`planning` or `open`). Columns in display order: `planning` → `open` → `inprogress` → `blocked` → `review` → `done`. `planning` holds ideas not yet ready to be picked up; it behaves exactly like `open` (start/schedule/link/isolate all work from both waiting columns).
- **Starting a card** (Start button / agent `board` tool / dependency trigger / scheduler) creates a session titled with the card title, moves the card to `inprogress`, links `sessionID`, and prompts the session with the title + description + acceptance criteria + attachments. A session link the card still carries is replaced (the old session, if alive, is aborted) — starting always means a fresh session, even after the card was moved back or its previous session was deleted. The card's `agent`, `model` and `variant` are used; empty values fall back to the defaults (build agent, last-selected/default model, provider-default thinking). The global composer's thinking level is **not** inherited by standalone cards. When the agent `board` tool creates a card without an explicit `variant`, the card stores the creating session's active thinking level; an explicit value (including `""` or `"default"`) overrides inheritance.
- **Dependencies**: a card with `blockedBy` only starts once every blocker is in `done` (missing blocker IDs count as satisfied). When a card reaches done, every waiting card whose `blockedBy` list is non-empty and fully satisfied is started automatically — cards without any `blockedBy` entry are never auto-started (they wait for a manual start). The legacy single `link` is migrated into the target's `blockedBy` on load and still accepted (deprecated) in the API — setting `link` to X is equivalent to adding the card to X's `blockedBy`. Config `board.max_running` caps how many cards the automatic flow runs at once (manual starts are never capped).
- **Blocked / needs attention**: an active card whose worker session asks a question through the `question` tool moves automatically from `inprogress` to `blocked`. Answering the final pending question moves it back to `inprogress` immediately; if several questions are pending, answering only one leaves it blocked. Dismissing or aborting a question does **not** count as an answer, so the card remains blocked until the user explicitly resumes it. An explicit user prompt, shell/command, ACP prompt or manual retry also moves a blocked card back to `inprogress`; when a question is still pending, that action supersedes the old question/run instead of queuing behind it, but only when all pending questions belong to the current run generation. Stale, untracked or mixed-run questions are rejected without side effects. Automated prompts (alarms, watchers, card starts, subagents) never unblock a card. Card-linked agents are instructed to move their own card to `blocked` when asking for input in a normal response instead of using the question tool, and back to `inprogress` when work resumes. Sessions without a linked card are unaffected. Automatic transitions are compare-and-swap on the linked session and expected source column: they never move `done`/`review`/waiting cards, and archived sessions are excluded. Deleting a session returns its linked `inprogress`/`blocked` card to `open`; archiving does the same while retaining the historical session link. Importing a board without session links returns a blocked card to `open`. Explicitly unlinking a blocked card also stops its run and returns it to `open`. Blocked cards with a linked session count toward `board.max_running`; sessionless blocked cards do not consume a slot.
- **Review stage**: a card enters `review` only by an explicit move (web UI drag, `PATCH /board/card/{id}` with `column: "review"`, or the agent `board` tool's `move` action) — a card's session going idle never moves the card or spawns a review session. When a card lands in `review`, the configured review agent (config `board.review_agent`, default the built-in `review` agent; `board.auto_review: false` disables the run) inspects the card's changes in a fresh session. Its report is attached to the card as `findings`. **Approve** (`POST /board/card/{id}/approve`) moves the card to `done` (merging an isolated worktree first); **reject** (`POST /board/card/{id}/reject`) moves it back to `inprogress` and prompts its session with the findings. A new explicit user prompt on the card's session moves it out of review automatically; automated prompts and archived sessions do not.
- **Worktree isolation**: when a card has `isolate: true` (or config `worktree.enabled` is on), its session runs in a fresh git worktree at `<repo>/.intellexor/worktrees/card-<id>` on a new branch `itx/card-<id>` (uniquified with `-2`, `-3`, … on retry), branched from config `worktree.base` or the repo's current HEAD. The session keeps the parent repo's project ID, so board and session storage stay grouped. `branch`/`worktreePath` are recorded on the card and `worktree` on the session. `POST /board/card/{id}/merge` merges the branch back (committing uncommitted worktree changes first), removes the worktree + branch, and returns the session to the repo directory.
- Moving a card to **`done`** prompts all `watchers` (on behalf of the user) and triggers the dependency flow.
- `sessionID` can only be set while the card is waiting (`planning`/`open`); setting a new value **replaces** any link the card still carries (a previous run that was moved back), and `""` clears it. `startAt` can only be set while waiting and unowned (`0` clears). `link` targets must exist, not be self, and be waiting; `blockedBy` entries must exist and not be self.
- **Live status**: the server keeps `status`/`statusText`/`startedAt`/`cost`/`tokens` in sync with the card's session — `running` while the session works, `waiting` when a question or permission is pending (needs attention), `blocked` after a non-retryable provider failure (with the error in `statusText`), `idle` otherwise. This runtime status is independent from the `blocked` **column**: a card in that column normally keeps `status: "waiting"` and `statusText: "waiting for user input"` across idle/retry/abort/usage refreshes until the user resumes it. A provider failure remains visible as runtime `status: "blocked"` with its error text. Moving a card to **Done keeps its session link and does not abort the run**, so the current linked session continues to update runtime status and usage there; the Done column itself is not an idle label. Runtime writes are guarded by session link, column, and run generation so delayed events from an older run or a re-linked session cannot overwrite newer state. Status changes ride on `board.updated` broadcasts.
- **Failure handling**: retryable provider errors (429/5xx, transport failures such as connection refused/DNS errors, mid-stream resets, stalls) are retried forever on an exponential backoff (5s doubling, capped at 10 min) until the endpoint recovers or the session is aborted — the card stays `running` with `retry` status events. Only non-retryable errors (4xx, bad request) mark the card `blocked` with the error. There is no model fallback: the card runs the model it is configured with.
- Deleting a card clears links and `blockedBy` entries pointing at it.

### 5.2 Endpoints

| Route | Body / params | Response |
|---|---|---|
| `GET /board` | — | **200** array of `Card`, display-ordered (column rank, then `order`) |
| `POST /board/card` | `{ "title": "...", "column": "open", "isolate": false, "attachments": [...], "agent": "", "model": "", "variant": "", "description": "", "criteria": "", "blockedBy": [] }` (column must be `""`/`"planning"`/`"open"`) | **200** created `Card` |
| `PATCH /board/card/{cardID}` | see below | **200** updated `Card` |
| `POST /board/card/{cardID}/start` | — | **200** `{ "sessionID": "ses_..." }` — starts a new agent session on a waiting card (the one shared start path: web UI Start button, board tool, done-link trigger and scheduler all use it). The card moves to `inprogress` linked to the session and the session is prompted in the background with the card's **full task**: title, description, acceptance criteria and attachments as file parts; the card's `agent`/`model`/`variant` and worktree isolation are honored. A session link the card still carries (a run moved back, or a stale link to a deleted session) is replaced — the linked session, if it still exists, is aborted first. 400 when the card is not waiting (already started/moved/deleted). |
| `POST /board/card/{cardID}/merge` | — | **200** updated `Card` (branch/worktreePath cleared); 400 when the card has no worktree or the merge fails |
| `POST /board/card/{cardID}/approve` | — | **200** updated `Card` (review → done, worktree merged); 400 when the card is not in review |
| `POST /board/card/{cardID}/reject` | — | **200** updated `Card` (review → inprogress, findings prompted to the session); 400 when the card is not in review |
| `DELETE /board/card/{cardID}` | — | **200** `true` |
| `GET /board/export` | — | **200** `{ "format": "intellexor.board", "version": 1, "exportedAt": ms, "cards": [Card] }` (attachment) |
| `POST /board/import?mode=replace\|merge` | body: export payload | **200** `{ "imported": <int> }` |

`PATCH /board/card/{cardID}` body — all fields optional pointers; only non-nil apply:

```jsonc
{
  "title": "...",        // rename
  "column": "done",      // move (triggers watchers/dependencies when moving to done)
  "before": "3",         // insert before this card in the target column (end if empty)
  "sessionID": "ses_...",// link a session (waiting+unowned only; "" clears)
  "link": "2",           // deprecated: set/clear done-link ("" clears) — adds/removes the card in the target's blockedBy
  "blockedBy": ["1"],    // replace the dependency list (existing card IDs, not self)
  "startAt": 1700000000000,  // schedule (unix ms; 0 clears; waiting+unowned only)
  "isolate": true,       // toggle worktree isolation (waiting cards only)
  "agent": "plan",       // agent the card runs with ("" = default)
  "model": "provider/model", // model the card runs with ("" = default)
  "variant": "high",    // thinking effort ("" = provider default)
  "description": "...",  // context beyond the title
  "criteria": "...",     // acceptance criteria
  "attachments": [ ... ] // replace the card's attachments (same shape as POST)
}
```

Move semantics: leaving a waiting column (`planning`/`open`) clears `startAt` (a schedule is consumed by the start); moving from `inprogress` **or `blocked`** back to a waiting column **stops** the card — the released session's agent is aborted, but the `sessionID` link is **kept** so the conversation stays viewable (the UI shows View + an unlink control; `sessionID: ""` removes the link explicitly, and a combined move+unlink still aborts the old session). Explicitly clearing the link of a blocked card without moving it also aborts the run and returns the card to `open`. Starting the card again always creates a **fresh** session and replaces the link. Moving to `done` keeps the session link and does not itself abort the run. Automatic question/user-attention transitions never move a card out of `done` or `review`.

Errors: 404 `Card not found: <id>`; 400 with messages like `"Cards can only be added to the planning or open column"`, `"unknown column"`, `"Only cards still waiting (planning or open) can be scheduled"`.

Import modes: `replace` (default) — board becomes exactly the import (session refs/watchers cleared, invalid columns coerced to `open`); `merge` — appended with fresh ids, links remapped.

All board mutations broadcast **`board.updated`** `{ "directory": "..." }` — clients re-fetch `GET /board`.

---

## 6. HTTP API — Cron jobs

### 6.1 Data model — `Job`

```jsonc
{
  "id": "cron_...",
  "title": "...",              // also the created session's title
  "prompt": "...",             // sent as the user message to each run's fresh session
  "spec": "@daily",            // see below
  "paused": false,
  "created": 0,                // unix ms
  "lastRun": 0,                // optional, unix ms
  "nextRun": 0,                // optional, unix ms — next fire time
  "sessions": ["ses_..."],     // optional — recent run sessions, newest last, cap 20
  "runs": 0
}
```

`spec` formats (server local timezone):

- 5-field cron: `minute hour dom month dow` — `*`, lists, ranges, steps, 3-letter month/day names, `7` = Sunday in dow.
- Macros: `@hourly` `@daily` `@midnight` `@weekly` `@monthly` `@yearly` `@annually`.
- `@every <duration>` — e.g. `@every 30m`, firing relative to now.

Every run starts a **fresh session** (no memory of previous runs — prompts must be self-contained). A background sweep (10 s) claims due jobs and broadcasts `cron.updated`.

### 6.2 Endpoints

| Route | Body / params | Response |
|---|---|---|
| `GET /cron` | — | **200** array of `Job` (oldest first) |
| `POST /cron` | `{ "title": "...", "prompt": "...", "spec": "..." }` — `prompt` + `spec` required | **200** created `Job` (nextRun armed) |
| `GET /cron/preview?spec=<expr>` | — | **200** `{ "next": <unix ms> }`; 400 on parse error |
| `PATCH /cron/{cronID}` | `{ "title"?, "prompt"?, "spec"?, "paused"? }` (pointers; all nil → 400 `"nothing to update"`) | **200** updated `Job` |
| `DELETE /cron/{cronID}` | — | **200** `true` |

Pausing holds only the next run (an already-started session keeps going); resuming re-arms `nextRun` from now without firing. All mutations broadcast `cron.updated` `{ "directory": "..." }`.

---

## 7. HTTP API — Alarms (wake-ups)

One-shot wake-ups for a session: at `triggerAt` a user message `alarm-triggered` (+ optional note) is injected into the session so the agent continues itself. A background sweep checks every 5 s; wake-ups due while the server was down fire right after startup.

### 7.1 Data model — `Alarm`

```jsonc
{
  "id": "alm_...",
  "sessionID": "ses_...",
  "triggerAt": 0,        // unix SECONDS, must be in the future on create
  "note": "...",         // optional context appended to the wake message
  "created": 0,          // unix SECONDS
  "fired": false
}
```

### 7.2 Endpoints

| Route | Body / params | Response |
|---|---|---|
| `GET /alarm` | — | **200** array of **pending** alarms, all sessions, newest first |
| `GET /alarm/session/{sessionID}` | — | **200** all alarms of that session (pending + fired) |
| `POST /alarm` | `{ "sessionID": "...", "triggerAt": <unix sec>, "note": "..." }` | **200** created `Alarm` (400 if sessionID missing/unknown, triggerAt ≤ 0 or in the past) |
| `POST /alarm/{alarmID}/trigger` | — | **200** the claimed `Alarm` (`fired: true`); injects the wake message now |
| `POST /alarm/session/{sessionID}/clear-finished` | — | **200** `{ "removed": <n> }` — deletes all already-fired alarms of the session; pending alarms are untouched |
| `DELETE /alarm/{alarmID}` | — | **200** literal `null` |

All alarm mutations broadcast **`alarm.updated`** `{ "directory": "..." }` on every hub of the project. The firing itself surfaces as a normal prompt (`message.updated` / `message.part.updated`), not a dedicated event.

---

## 8. HTTP API — Config, providers, auth

### 8.1 Config read/write

- `GET /config` (alias `GET /global/config`) → **200**: the merged config (`config.Info`):

```jsonc
{
  "$schema": "...", "shell": "...", "logLevel": "...",
  "model": "provider/model", "small_model": "provider/model",
  "username": "...", "autoshare": true, "autoupdate": true,
  "disabled_providers": [], "enabled_providers": [],
  "instructions": ["path/to/file"],
  "provider": { "<id>": { "name", "npm", "api", "env", "options": {"apiKey","baseURL","api","headers"}, "models": { "<mid>": {...} } } },
  "permission": {},                       // inert
  "compaction": { "auto": true, "reserved": 0.15 },
  "tool_output": { "max_lines": 0, "max_bytes": 0 },
  "worktree": { "enabled": false, "dir": ".intellexor/worktrees", "base": "" },
  "board": { "max_running": 0, "review_agent": "review", "auto_review": true },
  "disabled_tools": [], "commands": {}, "agent": {},
  "subagent_depth": 3, "mcp": {}, "share": "..."
}
```

- `PATCH /config` (alias `PATCH /global/config`) — body: any JSON object; top-level keys are shallow-merged into the **primary global config file** (`~/.config/intellexor/intellexor.json`). **200**: the body echoed back.

### 8.2 Config introspection & editing

- `GET /config/providers` → `{ "providers": [ { "id", "name", "env": [], "npm"?, "api"?, "models": {Model} } ], "default": { "<providerID>": "<modelID>" } }`
- `GET /config/files` → `{ "files": [ { "path", "scope": "global"|"project", "exists": true } ] }` — merge-precedence order; the last project entry is the create-if-missing target.
- `GET /config/entries` → `{ "providers": {id: {file, config}}, "agents": {id: {file, config}}, "builtin": [ {name, description, mode, color, hidden, order, overridden} ], "default_model": "...", "small_model": "..." }` — raw per-file entries. `builtin` lists every built-in agent (with its effective fields); `overridden: true` marks built-ins that have a config entry (the entry itself also appears under `agents`). `default_model`/`small_model` are the merged effective values (`""` when unset).
- `PUT /config/provider/{providerID}` — body `{ "file": "<config path>", "entry": {...} }`. `entry.npm` must be empty (auto-set to `"@ai-sdk/openai-compatible"`) or exactly that. **200** `true`.
- `DELETE /config/provider/{providerID}?file=<path>` → `true`.
- `PUT|DELETE /config/provider/{providerID}/model/{modelID}` — same `{file, entry}` body / `?file=` query. **200** `true`.
- `PUT|DELETE /config/agent/{agentID}` — same shapes; writes the `agent` section. **200** `true`. Writing an entry for a built-in name creates an override (fields set in the entry win, the rest keep built-in values); `DELETE` on it removes the override.
- `POST /config/agent-order` — body `{ "file": "<config path>", "agents": ["name", ...] }` — persists the agent sequence (drives `GET /agent` order, the composer dropdown and Tab cycling). Each agent gets `order = index*10`, written into the config file that already defines it (preserving its other fields) or, for agents without a config entry (pure built-ins), as a minimal `{ "order": n }` entry into `file`. Unknown agent names → **400**. **200** `true`.
- `PUT /config/small-model` — body `{ "file": "<config path>", "model": "provider/model" }` — sets the top-level `small_model` key (the lightweight model used for background tasks like session titles) in the chosen config file. **200** `true`.
- `DELETE /config/small-model?file=<path>` — removes the `small_model` key (falls back to the default model). **200** `true`.

### 8.3 Providers & auth

- `GET /provider` → `{ "all": [ { "id", "name", "source": "env"|"config"|"custom"|"api"|"wellknown"|"cli", "env": [], "key"?, "options": {"apiKey":"","baseURL":"..."}, "models": {Model} } ], "default": {pid: mid}, "connected": [pid], "last"?: { "providerID", "modelID", "variant"? } }` — the real API key is never returned. `source: "cli"` marks the built-in claude CLI provider (§8.3.1). `last` is the **globally last-selected model** (the provider/model/thinking level the user last picked in any composer, persisted app-wide in `<DataDir>/last-model.json`); absent until the first pick. Clients should use it as the composer default for fresh sessions instead of guessing a provider default.
- `GET /provider/auth` → `{ "<providerID>": [ { "type": "api", "label": "api key" } ] }` (label `"api key (env)"` for env-sourced providers).
- `PUT /auth/{providerID}` — body is one `auth.Info`: `{ "type": "api", "key": "sk-..." }` or oauth shape `{ "type": "oauth", "access", "refresh", "expires", "accountId" }`. Written to `<DataDir>/auth.json`. **200** `true`.
- `DELETE /auth/{providerID}` → `true`.
- `POST /provider/{id}/oauth/authorize` → `null`; `POST /provider/{id}/oauth/callback` → `true` (stubs).

#### 8.3.1 Claude CLI provider (`claude-cli`)

Anthropic Claude can run through the local **`claude` CLI** (Claude Code) instead
of an HTTP API. The provider id is `claude-cli`; it appears in `GET /provider`
automatically when the `claude` binary resolves on `PATH`, or when a
`provider.claude-cli` entry exists in config (set `"api": "claude-cli"` and
optionally `"options": {"command": "/path/to/claude"}`). The CLI owns the
credentials (`claude auth login`) and the conversation history: each turn the
server spawns

```
claude -p --output-format stream-json --verbose --include-partial-messages \
  [--model <modelID>] [--append-system-prompt <agent prompt>] [--resume <sessionID>]
```

in the session's directory with the prompt on stdin and the inherited
environment. The CLI-reported `session_id` is stored on the session as
`metadata.claudeSessionID` and passed back via `--resume` on later turns.
Stream lines are mapped onto the normal parts (`text`, `reasoning`, `tool`
with `state.status` running→completed/error, `retry`, `step-finish`); the
CLI's `result.total_cost_usd` becomes the turn cost and its token counts the
usage. Aborting the session kills the CLI's whole process group. Model ids
other than the placeholder `claude-code` are passed through as `--model`.

- `POST /provider/claude-cli/test` — the settings dialog's "Test connection":
  runs a minimal prompt (`Reply with exactly: OK`, `--output-format json`)
  through the configured CLI with a 30s timeout. **200**
  `{ "ok": true, "result": "...", "sessionID"?: "..." }` on success, **200**
  `{ "ok": false, "error": "<CLI stderr / timeout / unexpected output>" }`
  otherwise (a failed test is a result, not an HTTP error).

`provider.Model` shape:

```jsonc
{
  "id": "...", "name": "...", "release_date"?: "...",
  "tool_call": true, "attachment": true, "reasoning": true, "temperature": true,
  "efforts"?: ["low", "high", "xhigh"],
  "cost": { "input": 0, "output": 0, "cache_read"?: 0, "cache_write"?: 0 },
  "limit": { "context": 262144, "output": 65536 },
  "options"?: {}, "headers"?: {}, "interleaved"?: true
}
```

`efforts` lists the `reasoning_effort` levels the model's chat template is
known to accept. It comes from config — `models.<id>.reasoning` accepts either
the legacy boolean or opencode's models.dev v2 object shape
(`{"supported": true, "effort": [...], "toggle": …, "budget": {…}}`) — or from
engine discovery: OpenAI-compatible servers are probed for `/v1/models`
(`owned_by` names the engine: llama.cpp, vLLM, LM Studio, Ollama, SGLang,
TensorRT-LLM, TGI), llama.cpp's `/props`
(`chat_template_caps.reasoning_effort_levels`) supplies the exact levels its
loaded template accepts, and a 400 rejection listing `supported levels: …` is
parsed, cached and retried with a clamped level. When levels are known, the
requested effort is clamped onto them (nearest level, ties upward; an unset
variant picks the middle level), so templates that reject e.g. `medium` never
see a 400.

### 8.4 MCP servers

MCP servers are configured in the `"mcp"` section of config files, **opencode-compatible** (both the legacy `enabled` flag and the newer `disabled` flag are honored; a server is on unless explicitly turned off):

```jsonc
{
  "mcp": {
    "bridge0": {
      "type": "remote",
      "url": "https://localhost:8080/mcp/v1/server",
      "headers": { "Authorization": "Bearer xxxxx" },
      "enabled": true
    },
    "fs": {
      "type": "local",
      "command": ["npx", "-y", "@modelcontextprotocol/server-filesystem", "/tmp"],
      "environment": { "FOO": "bar" },   // optional, passed to the spawned process
      "cwd": "sub/dir"                   // optional, relative to the instance directory
    }
  }
}
```

Servers connect in the background when the instance is created (stdio for `local`, streamable HTTP for `remote`, with the `MCP-Session-Id` header echoed). Every tool a connected server advertises is offered to the model as `<server>_<tool>` (opencode's namespaced naming); `disabled_tools` entries match the qualified name.

- `GET /mcp` → `{ "<name>": ServerInfo }` where

```jsonc
// ServerInfo
{
  "name": "bridge0",
  "type": "remote" | "local",
  "status": { "status": "connected" | "connecting" | "failed" | "disabled", "error"?: "..." },
  "tools": [ { "name": "...", "description"?: "...", "inputSchema"?: {...} } ]
}
```

- `POST /mcp/{name}/reconnect` → `true` — drops and re-establishes one connection (unknown name → **404**).
- `PUT /config/mcp/{name}` — body `{ "file": "<config path>", "entry": {...} }` — writes one `mcp` entry (`entry.type` must be `"local"` with a non-empty `command` array, or `"remote"` with a `url`; unknown fields pass through) and reconnects it. **200** `true`.
- `DELETE /config/mcp/{name}?file=<path>` → `true` — removes the entry and drops its connection.
- `GET /config/entries` also returns `"mcp": {name: {file, config}}` (see §8.2) so clients can show which file defines each server.

---

## 9. HTTP API — Projects (workspaces)

Working directories with their own sessions/config, exposed in **opencode's `Project` shape** so the same clients work against both servers. (opencode resolves projects implicitly from the request directory; Intellexor keeps creation explicit via `POST /project`.)

- `GET /project` → **200** array of `Project.Info` (server default dir listed first even if unregistered):
  ```jsonc
  {
    // opencode Project.Info fields:
    "id": "<sha1 hex>",          // opencode's fallback id: sha1("directory:" + abs path)
    "canonical": "/abs",         // the project root
    "vcs": "git",                // present iff the dir is a git repo (worktrees included)
    "name": "...",               // user-assigned name or basename(directory)
    "time": { "created": 0, "updated": 0, "active": 0 },  // ms; created = registration time (0 for the default dir)
    "sandboxes": [],
    // Intellexor extensions (opencode clients ignore unknown fields):
    "directory": "/abs", "sessions": 0, "busy": false, "hasIdle": true,
    "questions": 0,              // sessions in this workspace currently blocked on a pending question tool call
    "lastActivity": 0
  }
  ```
  The `?archived=true` query param is accepted (opencode compat) but ignored — Intellexor does not archive projects or filter this project list. Session archiving is separate and is supported through `PATCH /session/{sessionID}` (§3.5).
- `GET /project/current` → **200** opencode's `Project.Current` for the request's directory (default: server dir):
  ```jsonc
  { "id": "<sha1 hex>", "directory": "/abs", "canonical": "/abs" }
  ```
- `POST /project` — body `{ "path": "/abs" }` (`"directory"` accepted as an alias) → **200** the `Project.Info`. Validates the directory (404 if missing, 400 if it's a file), eagerly creates the instance, and seeds `<dir>/intellexor.json` stub if no config exists. Idempotent.
- `PATCH /project/{projectID}` — opencode's `project.update`. Body `{ "name": "..." }` → **200** the updated `Project.Info`. Empty name resets to `basename(directory)`. `canonical`, `icon`, `commands` are accepted for shape compatibility but ignored. Unknown id → **404** `{ "name": "ProjectNotFoundError", "data": { "projectID": "...", "message": "..." } }`.

**Switching projects:** there is deliberately **no switch endpoint** (matching opencode). A client switches by passing `?directory=<abs>` (or the `x-opencode-directory` header) on every directory-scoped request — including `GET /event?directory=` for SSE. Instances are created lazily on first request; `POST /project` eagerly pre-creates the instance (and seeds its config) so the first switch is instant. Session-scoped routes (`/session/{id}/...`) don't need `?directory=` — the directory is resolved from the session record.

---

## 10. HTTP API — Misc

- `GET /global/health` → `{ "healthy": true, "version": "1.15.0" }`
- `GET /path` → `{ "home", "state", "config", "worktree", "directory" }`
- `POST /instance/dispose` → `true` (no-op)
- `GET /vcs` → `{ "branch": "...", "default_branch"?: "..." }` or `{}`
- `GET /vcs/status` → `[ { "file": "/abs/path", "additions": 0, "deletions": 0, "status": "modified"|"added"|"deleted" } ]` (additions/deletions always 0)
- `GET /vcs/diff?context=3&mode=branch` → `[ { "file", "patch", "additions", "deletions" } ]` (`mode=branch` diffs against `origin/HEAD`)
- `GET /vcs/diff/raw` → raw `text/x-diff` body
- `GET /agent` → `[ { "name", "description"?, "mode": "primary"|"subagent", "native": true|false, "hidden": false, "color"?, "model"?, "order": 0, "permission": [] } ]`
  Built-ins (`native: true`): `build` (default, `#034cff`), `plan` (read-only, `#a753ae`), `review` (review-stage findings, read-only, `#b7791f`), `orchestrator` (board/cron coordination, `#0d9f6f`), `general` (subagent, `#2090f5`), `explore` (subagent, `#fcb239`).
  The list is sorted by `order` (built-ins 0/10/20/30/40; config agents default to 1000). A config `agent` entry with a built-in name overrides that agent's fields — including `order`, so built-ins can be repositioned or resequenced from config. Config-defined agents (`native: false`) without an explicit `order` come after the built-ins (ties keep name order). `model` is the agent's `provider/model` override — a run with that agent uses it over the config default (explicit per-request/session selections still win). Requesting an unknown agent name errors (`unknown agent "x"`) instead of silently running as `build`.
- `GET /command` → `[ { "name", "description", "source": "command", "template", "hints": [] } ]` — built-ins `init`, `review`, `compact` plus config-defined commands.
- `GET /mcp` — live MCP server state (see §8.4); `GET /skill`, `GET /lsp`, `GET /formatter` → `[]` (stubs)
- `GET /file?path=<dir>&dirs=1` → `[ { "name", "path", "absolute", "type": "file"|"directory", "ignored": false } ]` (`.git`/`node_modules` marked `ignored: true` but still listed)
- `GET /file/content?path=<file>` → `{ "type": "text", "content": "..." }` (relative paths resolve against the instance directory)
- `GET /attachment/{id}` → serves a file the agent sent to the user via the **attach** tool, from `<DataDir>/attachments/`. `{id}` is the stored name (`<8 hex>_<basename>`); the original basename is recovered by stripping the prefix and used in `Content-Disposition`. Images and text/code files are served **inline** with a sniffed mime type; anything else — and any request with `?download=1` — gets `Content-Disposition: attachment`. `?format=base64` returns `{ "name", "mime", "data" }` (base64 body) instead of the raw bytes — the desktop webview uses this because its Api bridge returns string bodies only. Responses carry `X-Content-Type-Options: nosniff` and `Content-Security-Policy: sandbox` (untrusted content must not script the app origin). Unknown ids → 404; ids containing `/`, `\` or `..` → 400.
- `GET /doc` → OpenAPI stub
- `POST /log` → `true` (no-op)
- TUI stubs (`POST /tui/*`, `GET /tui/control/next`) → `true` (accepted, no-op)

---

## 11. SSE event stream

### 11.1 Endpoints

- `GET /event?directory=` — one instance's hub. Requires auth when a password is set (use `?auth_token=` for `EventSource`).
- `GET /global/event` — **all** directories; each frame wrapped as `{ "directory": "...", "payload": {id, type, properties} }`.

### 11.2 Frame format

Standard SSE: `event: message` (always the literal `message`) + `data: <json>`. The JSON payload is:

```jsonc
{ "id": "evt_...", "type": "<event type>", "properties": { ... } }   // properties never null
```

First frame on connect: `server.connected` `{}`. Heartbeat every 10 s: `server.heartbeat` `{}`. There is **no replay / Last-Event-ID** — on reconnect, re-fetch state via the REST API. Events are dropped (never queued) if a subscriber's buffer fills.

### 11.3 Event catalog

| Event type | `properties` | Notes |
|---|---|---|
| `server.connected` | `{}` | first frame |
| `server.heartbeat` | `{}` | every 10 s |
| `session.created` | `{ "sessionID", "info": Session }` | also fired for subagents, board cards, cron runs, forks, imports |
| `session.updated` | `{ "sessionID", "info": Session }` | any session mutation: rename, cost/tokens after each step, title generation, compaction start/end, revert |
| `session.deleted` | `{ "sessionID", "info": Session }` | |
| `session.status` | `{ "sessionID", "status": {"type":"busy"} \| {"type":"retry","attempt","message","next"} \| {"type":"compact"} \| {"type":"idle"} }` | |
| `session.idle` | `{ "sessionID" }` | a run finished |
| `session.error` | `{ "sessionID", "error": NamedError }` | step failed, or the prompt never started (provider unresolvable — the user turn + an error assistant message are persisted first so clients can render the failure) (aborts do NOT emit this) |
| `session.diff` | `{ "sessionID", "diff": [FileDiff] }` | cumulative per-session file changes |
| `session.compacted` | `{ "sessionID" }` | compaction succeeded |
| `message.updated` | `{ "sessionID", "info": UserMessage \| AssistantMessage }` | upsert by `info.id`; fires for user message saved, assistant created/finished/failed/aborted, compaction messages |
| `message.removed` | `{ "sessionID", "messageID" }` | |
| `message.part.updated` | `{ "sessionID", "part": Part, "time": ms }` | **the upsert channel for every part** — apply by `(messageID, part.id)` |
| `message.part.delta` | `{ "sessionID", "messageID", "partID", "field": "text", "delta": "..." }` | streaming token chunks; append-only, never persisted — reconcile with the next `message.part.updated` for that `partID` |
| `message.part.removed` | `{ "sessionID", "messageID", "partID" }` | |
| `permission.asked` / `permission.replied` | see §4.1 | ⚠ never emitted in the default build (permissions are inert) |
| `question.asked` | `{ "id", "sessionID", "questions": [...], "tool" }` | UI must reply via `POST /question/{id}/reply` |
| `question.replied` | `{ "sessionID", "requestID", "answers": [[string]] }` | |
| `question.rejected` | `{ "sessionID", "requestID" }` | |
| `todo.updated` | `{ "sessionID", "todos": [...] }` | |
| `command.executed` | `{ "name", "sessionID", "arguments" }` | after a slash command finishes |
| `board.updated` | `{ "directory" }` | no card payload — re-fetch `GET /board`. Fired on every board mutation **and** on card live-status changes (running/waiting/blocked, usage snapshots), so it can arrive frequently while cards run |
| `cron.updated` | `{ "directory" }` | re-fetch `GET /cron` |
| `alarm.updated` | `{ "directory" }` | re-fetch `GET /alarm` |
| `mcp.updated` | `{ "directory" }` | an MCP server connected, failed or was reconfigured — re-fetch `GET /mcp` |

**Client rendering model:** maintain state from REST, then apply events: `message.part.delta` appends to the streaming text buffer; `message.part.updated` upserts the authoritative part; `message.updated` upserts message metadata (cost/tokens/finish/error); `session.updated` refreshes the session record (context usage, title, status).

---

## 12. ACP protocol

ACP is **always on**, multiplexed with HTTP on the same port. It is **not WebSocket**: it is newline-delimited JSON-RPC 2.0 over a raw TCP socket (or stdio in embedded mode).

### 12.1 Connecting

1. Open a plain TCP socket to the server port.
2. The server peeks the **first byte** to classify the connection: `{` (or whitespace) → ACP; anything else (e.g. `G` of `GET`) → HTTP. **You have 30 seconds to send the first byte.**
3. Frames: one JSON object per line, `\n`-terminated. Max frame size **16 MiB**. `id` is a JSON **number**.

### 12.2 Client → agent requests

| Method | Params | Result |
|---|---|---|
| `initialize` | ignored | `{ "protocolVersion": 1, "agentCapabilities": { "loadSession": true, "promptCapabilities": { "embeddedContext": true, "image": true } }, "authMethods": [ { "id": "intellexor-auth", "name": "Intellexor", "description": "..." } ], "agentInfo": { "name": "Intellexor", "version": "..." } }` |
| `authenticate` | ignored | `null` (always succeeds) |
| `session/new` | `{ "cwd": "..." }` (optional) | `{ "sessionId": "ses_...", "modes": { "current": "build", "available": [ {"id":"build","name":"Build"}, {"id":"plan","name":"Plan"}, {"id":"orchestrator","name":"Orchestrator"} ] } }` |
| `session/load` / `session/resume` | `{ "sessionId": "...", "cwd": "..." }` | same shape as `session/new`; **replays history first** as `session/update` notifications (`user_message_chunk` / `agent_message_chunk` / `agent_thought_chunk`) |
| `session/list` | — | `{ "sessions": [ { "sessionId", "cwd", "updatedAt" } ] }` (`updatedAt` = unix **seconds**) |
| `session/set_model` / `session/set_mode` | ignored | `null` (no-ops) |
| `session/prompt` | `{ "sessionId": "...", "prompt": [contentBlock], "messageId"?: "..." }` | `{ "stopReason": "end_turn"|"cancelled"|"max_tokens"|"refusal", "usage": { "cost", "tokens": { "input", "output", "reasoning", "cacheRead", "cacheWrite" } } }` |

`contentBlock`: `{ "type": "text", "text": "..." }` | `{ "type": "image", "data": "<raw base64>", "mimeType": "image/png" }` | `{ "type": "resource", "text"? | "uri"? }` | `{ "type": "resource_link", "uri": "..." }`. Unknown types are silently dropped.

**Streaming:** `session/update` notifications arrive on the same socket **while `session/prompt` is still pending** — read concurrently; match responses by numeric `id`. Requests are handled in per-request goroutines (responses may be out of order).

### 12.3 Agent → client notifications

Envelope: `{"jsonrpc":"2.0","method":"session/update","params":{ "sessionId": "...", "update": {...} }}`

| `update.sessionUpdate` | `update` fields |
|---|---|
| `agent_message_chunk` | `{ "messageId", "content": { "type": "text", "text": <delta> } }` |
| `agent_thought_chunk` | same shape (reasoning deltas) |
| `user_message_chunk` | same shape (history replay of user text) |
| `tool_call` | `{ "toolCallId", "title", "kind", "status": "pending", "rawInput" }` |
| `tool_call_update` | `{ "toolCallId", "title"?, "kind", "status": "in_progress"|"completed"|"failed", "content"?: [ { "type": "content", "content": { "type": "text", "text": ... } } ], "rawInput"?, "rawOutput"? }` |

`kind` mapping: bash/shell→`execute`, webfetch→`fetch`, edit/apply_patch/patch/write→`edit`, grep/glob/context/invalid→`search`, read→`read`, task→`think`, else `other`.

### 12.4 Agent → client requests (the client must answer)

Only one: **`session/request_permission`** (only for sessions created/loaded on that connection; inert in default builds since permissions are auto-granted, but implement it anyway):

```jsonc
// request
{ "jsonrpc":"2.0", "id": 7, "method": "session/request_permission",
  "params": { "sessionId": "...", "toolCall": { "toolCallId": "...", "kind": "execute", "rawInput": {...} },
              "options": [ {"optionId":"once","kind":"allow_once","name":"Allow once"},
                           {"optionId":"always","kind":"allow_always","name":"Always allow"},
                           {"optionId":"reject","kind":"reject_once","name":"Reject"} ] } }
// response
{ "jsonrpc":"2.0", "id": 7, "result": { "optionId": "once" } }
```

Anything but `once`/`always` (or `allow_once`/`allow_always`) is treated as `reject`; an unanswered/failed call auto-rejects.

The server **never** sends `fs/*` or `terminal/*` requests.

### 12.5 Client → agent notifications (no `id`, no response)

- `session/cancel` with `{ "sessionId": "..." }` → aborts that session (the pending `session/prompt` returns `stopReason: "cancelled"`).
- `cancel` (no params) → aborts all sessions of this connection.

### 12.6 Errors

`{ "code": int, "message": string, "data"?: any }`:

| Code | Meaning |
|---|---|
| `-32700` | parse error (invalid JSON line; response has `"id": null`) |
| `-32601` | `method not found: <method>` |
| `-32602` | invalid params |
| `-32000` | server error: session not found (`session %q not found`), prompt failure, or agent error `"<ErrorName>: <message>"` |

---

## 13. Typical client flows

### 13.1 Interactive chat (HTTP + SSE)

1. `GET /global/health` → verify server + version.
2. `GET /event` (or `/global/event`) — open the SSE stream **first**.
3. `POST /session` → create a session (or `GET /session` to list).
4. `POST /session/{id}/prompt_async` with `parts: [{"type":"text","text":"..."}]` → 204.
5. Render from events: `message.updated` (new assistant message), `message.part.delta` (stream text into the UI), `message.part.updated` (authoritative parts, tool rows with status/input/output), `session.status` (busy/retry/idle indicator), `session.updated` (cost/tokens/context).
6. `session.idle` (or `session.status` type `idle`) → turn finished.
7. `POST /session/{id}/abort` to stop.
8. If `question.asked` arrives → show the dock → `POST /question/{id}/reply`.

### 13.2 Board tab

1. `GET /board` → render six columns (`planning`, `open`, `inprogress`, `blocked`, `review`, `done`) sorted by `order`.
2. Subscribe to `board.updated` → re-fetch `GET /board` (payload has no cards; also fires on card status changes).
3. Create: `POST /board/card`. Move/reorder/link/schedule/edit: `PATCH /board/card/{id}`. Delete: `DELETE /board/card/{id}`.
4. Start button → `POST /board/card/{id}/start` — returns `{ "sessionID": ... }`; the server creates the session, moves the card to `inprogress` and prompts it with the full task (title, description, criteria, attachments) in the background (watch `session.created` + `board.updated`).
5. Review cards: `POST /board/card/{id}/approve` (→ done) or `/reject` (→ inprogress + findings prompt). Blocked cards: open their linked session and answer the question or send an explicit prompt to return them to inprogress.
6. Export/import via `GET /board/export` / `POST /board/import?mode=`.

### 13.3 Cron tab

1. `GET /cron` → list; `cron.updated` → re-fetch.
2. `POST /cron` to create; `GET /cron/preview?spec=` to validate + show next fire time while editing.
3. `PATCH /cron/{id}` for edit/pause/resume; `DELETE /cron/{id}`.
4. "View" jumps to `job.sessions[last]`.

### 13.4 ACP client

1. TCP connect → first byte `{` → `initialize` → `session/new`.
2. `session/prompt`; read `session/update` notifications concurrently; answer `session/request_permission` if asked.
3. `session/cancel` notification to abort; `session/load` + history replay to resume.

### 13.5 Config / settings UI

1. `GET /config` + `GET /config/files` + `GET /config/entries` → render editors.
2. `PUT /config/provider/{id}` / `.../model/{id}` / `PUT /config/agent/{id}` with `{file, entry}` to write; `DELETE ...?file=` to remove.
3. `GET /provider` + `GET /provider/auth` → provider/model pickers; `PUT /auth/{providerID}` `{"type":"api","key":"..."}` to store keys.
4. `GET /agent` → agent picker; `GET /command` → slash-command menu.

---

## 14. Endpoint quick reference

| Method & path | Purpose |
|---|---|
| `GET /global/health` | health + version |
| `GET /event`, `GET /global/event` | SSE streams |
| `GET/POST /session` | list / create |
| `GET/PATCH/DELETE /session/{id}` | read / update / delete |
| `GET /session/status` | busy sessions map |
| `GET /session/{id}/children` | subagent children |
| `GET/DELETE /session/{id}/todo` | todo list |
| `GET /session/{id}/diff` | cumulative file diffs |
| `GET /session/{id}/worktree/diff` | worktree diff vs base (isolated sessions) |
| `GET /session/{id}/message` | messages + parts (`?limit=`, `?limit=&before=` for lazy history) |
| `POST /session/{id}/message` | blocking prompt |
| `POST /session/{id}/prompt_async` | async prompt (204) |
| `POST /session/{id}/retry` | retry latest failed turn by assistant `messageID` (204) |
| `DELETE /session/{id}/message/{mid}[/part/{pid}]` | delete message / part |
| `POST /session/{id}/abort` | stop the run |
| `POST /session/{id}/shell` | `!` command |
| `POST /session/{id}/command` | slash command |
| `POST /session/{id}/summarize` | compact now |
| `POST /session/{id}/fork` | fork at message |
| `GET /session/{id}/export` / `POST /session/import` | export / import |
| `POST /session/{id}/revert` / `unrevert` | rewind / restore |
| `POST /session/{id}/permissions/{pid}` | reply to permission |
| `GET /permission` + `POST /permission/{id}/reply` | permissions (inert) |
| `GET /question` + `POST /question/{id}/reply|reject` | question dock; lists/routes pending requests across same-project instances, including isolated worktrees |
| `GET /board` | cards |
| `POST /board/card`, `PATCH/DELETE /board/card/{id}` | mutate; columns include `blocked`, active-card stop/unlink recovery |
| `POST /board/card/{id}/start` | start a waiting card: new session linked + prompted with the full task |
| `POST /board/card/{id}/merge` | merge an isolated card's worktree branch + cleanup |
| `POST /board/card/{id}/approve`, `POST /board/card/{id}/reject` | resolve a review card (done / back to inprogress) |
| `GET /board/export`, `POST /board/import?mode=` | backup / restore |
| `GET/POST /cron`, `GET /cron/preview?spec=`, `PATCH/DELETE /cron/{id}` | cron jobs |
| `GET /alarm`, `POST /alarm`, `GET /alarm/session/{sid}`, `POST /alarm/session/{sid}/clear-finished`, `POST /alarm/{id}/trigger`, `DELETE /alarm/{id}` | wake-ups |
| `GET/PATCH /config`, `GET /global/config`, `PATCH /global/config` | config |
| `GET /config/providers`, `/config/files`, `/config/entries` | introspection |
| `PUT/DELETE /config/provider/{pid}[/model/{mid}]`, `PUT/DELETE /config/agent/{aid}`, `POST /config/agent-order`, `PUT/DELETE /config/small-model` | config editing (`?file=` on DELETE) |
| `GET /provider`, `GET /provider/auth`, `PUT/DELETE /auth/{pid}` | providers & keys |
| `POST /provider/claude-cli/test` | claude CLI "Test connection" (§8.3.1) |
| `GET/POST /project`, `GET /project/current`, `PATCH /project/{id}` | projects (workspaces) |
| `GET /path`, `GET /vcs`, `/vcs/status`, `/vcs/diff`, `/vcs/diff/raw` | paths & git |
| `GET /agent`, `GET /command`, `GET /mcp` | agents, commands, mcp |
| `POST /mcp/{name}/reconnect`, `PUT/DELETE /config/mcp/{name}` | mcp reconnect & config editing (`?file=` on DELETE) |
| `GET /file`, `GET /file/content` | file browser |
| `GET /attachment/{id}` | files the agent sent via the attach tool |
| `GET /doc` | OpenAPI stub |

---

## 15. UI requirements & feature-parity spec

This section specifies **what a complete Intellexor UI must do**. Sections 1–14 define the protocol; this section defines the product. It is derived from the current reference implementation (`web/assets/` — a ~6,600-line vanilla-JS single-page app) and is written so an agent can build a **completely new UI** (any framework) against a **running Intellexor instance** without reading the reference code. Where a requirement maps to an endpoint or event, it is named explicitly.

### 15.1 Deployment & packaging constraints

- **The UI is compiled into the binary.** Assets live in `web/assets/` and are loaded via `go:embed` (`web/embed.go`). There is **no dev server and no hot reload** — any asset change requires `go build`. A replacement UI must either replace the files in `web/assets/` (keeping `embed.go`) or be served by the same mechanism.
- **One port serves everything.** The UI, the HTTP API, and ACP share a single socket (default 4096; the URL the server prints is the source of truth). The UI must use **relative URLs** — it may be served from any host/port.
- **Directory routing is a query param, not a path prefix.** All API calls append `?directory=<abs path>` (§1.3); the UI never relies on URL-path-based instance routing.
- **Desktop mode:** when built with the `desktop` tags, the same UI runs inside a Wails webview. The reference UI detects this and swaps `fetch`/`EventSource` for the Wails bridge (`window.go.main.Api.Call`, `window.runtime.EventsOn("server-event", …)`). A new UI may ignore this and use plain HTTP/SSE — the server side is identical — but must not break when `window.go` is absent.
- **No build toolchain is required** (the reference UI is framework-free with two vendored libs: `marked` for markdown and `DOMPurify` for sanitization). A new UI may use a bundler, but its output must land in `web/assets/` and be committed.
- **Static assets that must exist** (served from the embedded FS): `/logo.png` (favicon + branding), `/notification.mp3` (completion sound), and — only if speech-to-text is kept — `/stt-worker.js` plus the `/stt/` ONNX bundle. Everything else is optional.

### 15.2 Information architecture & layout

Required top-level structure (names are free; behavior is not):

1. **Icon rail** (far left, ~64px): brand/logo, sidebar toggle, board-panel toggle, current workspace avatar, other open workspaces, new-workspace button, settings button.
2. **Board panel** (optional left panel, ~300px): compact list with `blocked` (“Needs Attention”) first, then `inprogress` + `review` + `open` + `planning` kanban cards; click opens the session/board. A blocked-count badge is shown on the rail button and Board tab even while the panel is closed.
3. **Session sidebar** (~280px): workspace title, "New session" button, a session search box (title filter, §15.6), session list grouped by day (Today / Yesterday / Older), sorted by `time.updated` descending, with an "Archived (N)" collapsible section.
4. **Main area**: everything else — workspace tab bar, session tab bar, and the active view.
5. Overlays: modal root and a toast stack (bottom-right).

**Views** (hash routing is the reference approach; any router is fine):

| View | Trigger | Content |
|---|---|---|
| Landing / new session | `#/` | Brand mark, hint text, composer. Sending creates the session lazily. |
| Chat | `#/{sessionID}` | Header + timeline + composer. |
| Subagent (read-only) | `#/{childSessionID}` | Same timeline, no composer; "← Back to parent" + "subagent · read-only" badge. |
| Kanban board | `#/board` | Fixed first tab in the session tab bar. |
| Cron jobs | `#/cron` | Fixed last tab. |

**Tab bars:**

- **Workspace tabs** — one per open working directory; persisted client-side; switching workspaces must **not** reload the page (tear down directory-scoped state, refetch boot data, reconnect SSE with the new `?directory=`). Show an "unseen activity" dot per workspace (compare last-visited timestamp against `GET /project`'s `busy`/`lastActivity`).
- **Session tabs** — Board (fixed first), one tab per open session (persisted per workspace), "+" (new session), Cron (fixed last). Tab indicators: spinner (busy), yellow dot (pending permission), red dot (error), unseen dot, ⏰ (pending alarm). Middle-click closes; right-click renames. A "pending" tab may be created client-side before the session exists; the backing session is created via `POST /session` immediately or lazily on first send, then the placeholder id is swapped.

**Responsive:** below 768px the sidebar and board panel become off-canvas drawers with a backdrop; the rail shrinks; the timeline/composer tighten. The app must be usable at phone widths.

### 15.3 Design system

The reference implementation defines a token-based theme; a new UI should keep the *mechanism* (semantic tokens re-declared per theme on `<html data-color-scheme="…">`) even if it changes the values.

- **Theme switching:** three-state (system / light / dark), persisted in `localStorage`. `system` follows `matchMedia("(prefers-color-scheme: dark)")` with a live change listener. The active theme is applied by setting `data-color-scheme` on `<html>` — **not** via `@media` queries — so JS can resolve "system" itself.
- **Required semantic tokens** (per theme): surfaces (`bg-base`, `bg-deep`, `layer-1..4`), text (`text-base`, `text-muted`, `text-faint`, `text-inverse`), borders (`border-weak/base/strong`), accent + accent-fg, hover/active surfaces, status pairs (ok/warn/err as bg+fg), diff tints (add/del), code background, shadow, and a glass token (`rgba` surface + `backdrop-filter: blur`) for floating panels.
- **Reference palette:** grey ramp `#080808 → #ffffff` (13 steps); accent `#3b5cf6` (light) / `#a2bcff` (dark); diff add `#12c905` / del `#fc533a`; fonts Inter (UI) + JetBrains Mono (mono); radii 4–12px; base font 14px/150%.
- **Motion:** subtle — hover transitions ~.15s, panel collapse .18s, modal/toast entrances .15–.2s, streaming "shimmer" and bouncing-dots indicators. **All animation must be disabled under `prefers-reduced-motion: reduce`.**
- **Scrollbars:** custom, thin (8px), theme-aware.

### 15.4 Chat view — composer

The composer is the heart of the app. Requirements:

- **Input:** auto-growing textarea (max ~240px), Enter sends, Shift+Enter newlines, IME-composition-safe (don't send while composing).
- **Per-session drafts:** text and attachments are kept per session (and for the landing view) and survive tab switches and re-renders; caret/focus must be preserved across re-renders.
- **Attachments:** "+" button **and paste** (images/files) → chips with remove buttons; sent as `{type:"file", mime, url (data URL), filename}` parts (§3.14).
- **Three send modes** (§3.14, §3.17, §3.18):
  - text starting with `!` → `POST /session/{id}/shell` (visual "shell mode" styling while the draft starts with `!`);
  - text starting with `/` matching a command from `GET /command` → `POST /session/{id}/command`;
  - otherwise → `POST /session/{id}/prompt_async` with `{agent, model?, parts}`.
- **Slash-command menu:** typing `/` opens a filterable popover of `GET /command` results plus client-side UI commands (`/undo`, `/redo`, `/new`, `/models`); keyboard navigation (↑/↓/Enter/Tab/Escape); commands whose template contains `$ARGUMENTS`/`$1` keep the `/name ` prefix so arguments can be typed.
- **Agent selector:** from `GET /agent` (built-ins plus config-defined agents), persisted per workspace; a persisted pick that no longer exists is toasted and reset to `build`.
- **Model selector:** searchable popover over `GET /provider` (grouped by provider, sorted by `release_date` desc), persisted per workspace. When nothing is pinned, the composer defaults to the server's globally last-selected model (`last` in the `GET /provider` response, thinking level included) instead of the first connected provider's default.
- **Send/stop toggle:** while the session is busy the send button becomes **Stop** → `POST /session/{id}/abort`; **Escape also aborts**. After aborting, if the session is still busy ~1.5s later, toast "Abort requested — waiting for the running tool to exit…".
- **Docks above the composer** (priority order: permissions > questions > todos; plus the mic dock when recording) — see §15.9.
- **Hint row:** current git branch from `GET /vcs` (or "No Git").

### 15.5 Chat view — timeline

- **Load:** `GET /session/{id}/message?limit=100` — only the last ~100 *display units* are kept (a user prompt, response text block, thinking block, or tool call each count as one; synthetic/ignored parts are free). SSE events for messages older than the loaded window must be **ignored** to prevent out-of-order appends. Re-fetches must not clobber locally buffered streaming text (longer-text-wins).
- **Lazy history:** scrolling to the top fetches older pages with `GET /session/{id}/message?limit=100&before=<oldestLoadedID>` and prepends them (re-anchor the scroll position to the previously-topmost message). An empty page = start of conversation; show a "Start of conversation" divider and stop fetching. The display cap grows by one page per fetch so streamed tail messages cannot evict loaded history.
- **Render from events** (§11.3): `message.updated` (new message), `message.part.delta` (stream text — throttle re-renders to ~120ms), `message.part.updated` (authoritative parts; patch in place when possible), `message.removed`, `session.status`, `session.idle`, `session.error`.
- **User messages:** plain-text bubble (escaped, *not* markdown), attachment chips (image thumbnails), hover-revealed meta (agent · model, time), **Copy** button, and **Revert** button → `POST /session/{id}/revert {messageID}` (puts the message text back into the composer and reloads). When `sess.revert` is set, show a **revert banner** with Restore → `POST /session/{id}/unrevert`.
- **Assistant messages:** markdown rendering (GFM, `breaks: true`) **sanitized with DOMPurify**; fenced code blocks get a copy button; links open in new tabs (`rel="noopener"`). A **Fork** button → `POST /session/{id}/fork {messageID}` → navigate to the cloned session. On error, an error card; the latest eligible failed turn also has **Retry** → `POST /session/{id}/retry {messageID}` (§3.15a). Completed messages show a meta line (agent · model · duration).
- **Part types to render** (§2.3):
  - `text` — markdown bubble; skip `synthetic`/`ignored`/empty parts.
  - `reasoning` — collapsible "🧠 Thinking [N chars]" row, collapsed by default; open/closed state must survive re-renders; live char count while streaming.
  - `tool` — see below.
  - `file` — attachment chip row.
  - `retry` — "retrying — attempt N" line.
  - `compaction` — "Session compacted" divider; a message with `info.summary` renders the streaming summary.
- **Tool call rows:** header (icon + friendly name + sub-label + animated ellipsis while running + chevron); `+N −M` changes badge from `state.metadata.filediff`; collapsible body **lazily filled on first open**; user's open/closed choice survives re-renders; errored tools (`state.status === "error"`) default open with an error card. Per-tool minimum:
  - `bash` → "Shell", command as sub-label, `<pre>` body with `$ command` + `metadata.output`.
  - `read` → "Read", file basename, output body.
  - `edit`/`write`/`apply_patch` → **diff body** (render `metadata.diff` unified-diff with add/del/hunk styling), **default open**.
  - `task` → subagent row; if `state.metadata.sessionId` exists the row links to the child's read-only session view (spinner while the child is busy).
  - `todowrite` → **not rendered in the timeline** (todos appear in the dock).
  - `attach` → "Attachment", file name (+ optional description) as sub-label, **default open**; body renders `state.metadata.attachment` (`{name, mime, kind, size, url, description}`): `kind: "image"` → inline `<img src="{url}">` (click → full-size modal), `kind: "text"` (≤512 KB) → fetch `{url}?format=base64` via the API wrapper and render color-coded code (highlight.js, language from the extension), anything else → download card. Downloads: web mode uses a plain `{url}?download=1` anchor; desktop mode fetches the base64 envelope through the bridge and saves it as a Blob (the bridge returns string bodies only).
  - `grep`/`glob`/`webfetch`/`question`/`invalid` → friendly labels; unknown tools → capitalized name + output body.
- **Thinking indicator:** while status is `busy`/`retry`/`compact`, show a shimmer row ("Thinking" + animated dots + right-aligned `agent · model` label); `retry` shows "retrying in Ns — attempt #N" from `status.next`/`status.attempt`; `compact` shows "Compacting".
- **Autoscroll:** stick to bottom when within ~60px of it; floating "jump to latest" button when scrolled up >200px.
- **No message editing/deletion UI is required** (the endpoints exist, §3.11–3.12, but the reference UI only exposes revert).

### 15.6 Session management

- Create (`POST /session`), rename (`PATCH /session/{id} {title}` — via context menu or double-click on the header title), archive (`PATCH {time:{archived: <ms>}}`; restore with `0`), delete (`DELETE /session/{id}` with confirm).
- Sidebar rows show status indicators: spinner (busy/retry/compact), yellow dot (pending permission), red dot (errored), unseen dot (new user message while not viewing), ⏰ (pending alarm).
- **Sidebar search:** a plain client-side title filter above the session list (case-insensitive substring match, applied to both the active list and the Archived section; empty state reads `No sessions matching "<query>"`). Not persisted — the box is empty on a fresh load. Escape clears the filter, then blurs.
- **Context/cost display:** header SVG ring showing `sess.context` (fallback: last assistant message tokens) vs the model's `limit.context`; click opens a popover with Total Tokens, Context, Context Limit, Usage %, Input/Output/Reasoning/Cache Read/Cache Write, and Total Cost (`sess.cost`). Abbreviate numbers (k/M).
- **Export:** `GET /session/{id}/export` → download `intellexor-session-{slug}.json`. **Import:** only while the session is empty → file picker → `POST /session/import` → navigate to the new session.
- **Subagents:** `GET /session/{id}/children`; child sessions are viewable read-only.
- Last-open chat per workspace is restored on boot.

### 15.7 Kanban board

- Six columns `planning` / `open` / `inprogress` / `blocked` / `review` / `done` (§5), cards sorted by `order`; per-column collapse persisted (collapsed columns become vertical buttons in a rail, still droppable). Reload on `board.updated`.
- **Create:** header modal (with a Planning/Open column picker) **and** an inline "Add card…" textarea pinned to the bottom of the Planning and Open columns — all support attachments/paste; `POST /board/card {title, column:"planning"|"open", attachments, isolate?, description?, criteria?, agent?, model?}`. Drafts survive re-renders. Cards can only be created in a waiting column. Enter creates; Ctrl/Shift+Enter newline. Both creators offer an **"Isolate in a git worktree"** toggle (`isolate: true`); the modal also offers description, acceptance criteria, agent and model.
- **Edit/delete:** waiting cards (Planning/Open) only — edit modal or double-click title (contenteditable) → `PATCH /board/card/{id}` (also description/criteria/agent/model); delete with confirm.
- **Move:** HTML5 drag & drop with insert-before computed from pointer position; optimistic local reorder, then `PATCH {column, before}`. Moving an active card back to a waiting column asks "Stop the agent?"; moving it to Done uses a separate completion confirmation because the session link is kept and the run is not aborted by that move alone.
- **Start:** waiting cards (Planning/Open) get **Start** → `POST /board/card/{id}/start` (§5.2) → open a tab for the returned `sessionID` without switching. The server does the rest (session, move to inprogress, full-task prompt). Cards with `sessionID` get **View**; blocked cards label it **View** and open the session so the user can answer/unblock. Waiting cards that kept the link of a moved-back run also get a small **unlink** icon (`PATCH {sessionID: ""}`); cards show a spinner whenever a linked worker or review session is busy, regardless of column.
- **Dependencies:** waiting cards with unmet `blockedBy` render a "⛔ blocked by #x, #y" badge; they start automatically once their blockers are done (server-side, capped by `board.max_running`).
- **Live status:** cards show a status row — spinner + elapsed time while `running`, "⏳ waiting for input" when a question/permission is pending, "⛔ <error>" when runtime `status` is `blocked` — plus a tokens/cost snapshot (`c.tokens`, `c.cost`). Activity is derived from the same live `GET /session/status` map and `session.status` events used by session tabs and Stop, for both `sessionID` and `reviewSessionID`, in every column. A stale persisted snapshot cannot hide a busy session or keep an idle one running. Cards in the `blocked` **column** normally show “waiting for user input” and pulse, even after dismiss/abort; a provider failure remains visible as runtime `status: "blocked"`. Done cards never print an "idle" label; they show live activity when their retained session is still running and otherwise only usage/findings. This is distinct from provider-failure runtime status and from `blockedBy` dependency badges.
- **Needs attention:** the compact board panel lists Blocked first as “Needs Attention”. The rail board button and fixed Board tab show a blocked-count badge even when the panel is closed; blocked cards/rows pulse until an actual answer or explicit user prompt returns them to In Progress.
- **Review stage:** cards in `review` show the review agent's `findings` and **Approve** (`POST /board/card/{id}/approve`) / **Reject** (`POST /board/card/{id}/reject`) buttons. Reject sends the card back to In Progress and prompts its session with the findings.
- **Schedule:** waiting cards get **Schedule** → datetime picker + presets (1h/2h/8h/24h) → `PATCH {startAt}` (unix ms; 0 removes). Show a 🕐 badge with humanized time; the server starts the card.
- **Linking (follow-ups):** each card has a draggable link pill; dropping it on an Open card sets `PATCH {link: dst}` — when the source is done, the target auto-starts (equivalent to adding the source to the target's `blockedBy`). Render animated dashed SVG bezier curves between linked cards (border-to-border, highlighted on hover); redraw on resize/scroll. Click the pill to unlink (`link: ""`).
- **Watchers:** show 👁 + count (`c.watchers`).
- **Worktree isolation:** cards with `c.branch` show a branch chip (tooltip: the worktree path), a **Diff** button (`GET /session/{sid}/worktree/diff`, §3.28, rendered as a patch) and a **Merge** button (confirm → `POST /board/card/{id}/merge`, §5.2 — merges the branch into the repo and removes the worktree).
- **Export/import:** `GET /board/export`; import via file picker with an explicit **Merge** or **Replace** choice → `POST /board/import?mode=merge|replace`.
- **Orchestrator chat column:** a full chat panel pinned to agent `orchestrator`, living in a real session (id persisted per project). Reuses the timeline renderers, has its own composer/streaming/abort, is collapsible to a thin vertical strip and horizontally resizable (~230–720px). "+" offers chat history (previous orchestrator sessions) or New chat.

### 15.8 Cron & alarms

- **Cron tab** (§6): rows with a running indicator (⏳ while any run session is busy), title, "paused" badge, spec, "next {rel}", "last {rel}", "N runs", prompt preview. Actions: Pause/Play (`PATCH {paused}` — pause holds only the next run), View (newest busy run session, else last), Edit, Delete (confirm). Create/edit modal: title, prompt, schedule field accepting cron expressions / `@macros` / `@every <duration>`, presets, and **live validation** via debounced `GET /cron/preview?spec=…` showing the next fire time or an error. Reload on `cron.updated`.
- **Alarms** (§7): `GET /alarm` (map sessionID → earliest `triggerAt`, **unix seconds**) drives ⏰ indicators in header/tabs/sidebar. ⏰ opens a modal listing the session's alarms (`GET /alarm/session/{sid}`) with live countdowns, **Trigger now** (`POST /alarm/{id}/trigger`), and Delete. "Add scheduled message" → note + datetime picker + presets (5/15/30 min, 1h, Tomorrow 9:00) → `POST /alarm {sessionID, triggerAt (unix s), note}` — the session receives an `alarm-triggered` user message at that time.

### 15.9 Docks: permissions, questions, todos

All docks render **above the composer**, only for the current session or its task children.

- **Permission dock** (⚠ inert in the default build — implement anyway, it's harmless): "Permission required" + human description + pattern chips; buttons **Deny / Allow always / Allow once** → `POST /permission/{id}/reply {reply: "reject"|"always"|"once"}`. Events: `permission.asked` / `permission.replied`.
- **Question dock** (live — the `question` tool, §4.2): a multi-question wizard — "N of M" progress, question text, option buttons (single- or multi-select per `multiple`), free-text input for custom answers, Back/Next/Submit, and **Dismiss** (`POST /question/{id}/reject`). Wizard state (answers/step/draft) must survive composer re-renders. Submit → `POST /question/{id}/reply {answers}`. Events: `question.asked` / `question.replied` / `question.rejected`.
- **Todos dock:** "X of N todos completed" checklist with ✓/current styling; clear button (`DELETE /session/{id}/todo`) when idle. Event: `todo.updated`; initial load `GET /session/{id}/todo`.

### 15.10 Settings / config UI

Two-pane modal (side nav: **General / Providers / Agents / MCP**; Models reached per-provider):

- **General:** color scheme segmented control (system/light/dark); animated-background on/off; small model (same popover picker as the composer, with a "Default model" clear option and a config-file select) → `PUT/DELETE /config/small-model`; server version from `GET /global/health`.
- **Providers:** list from `GET /config/entries` (name, model count, type badge, file path). Add/Edit form: ID, type (`@ai-sdk/openai-compatible`), display name, endpoint URL (`options.baseURL`), API key (`options.apiKey`), target config file (`GET /config/files`; default to the closest existing project file). Save: `PUT /config/provider/{id} {file, entry}` (whole-entry replace; preserve unknown fields). Remove: `DELETE /config/provider/{id}?file=…` with confirm.
- **Models:** per-provider list with capability badges (tools/reasoning/attachments/temperature) and limits. Add/Edit: model ID, name, capability checkboxes, context/output limits → `PUT /config/provider/{id}/model/{mid} {file, entry}`; `DELETE …?file=…`.
- **Agents:** one unified list in effective order (from `GET /agent`, which is sorted by `order`), covering built-ins (badged `built-in`, or `built-in override` when a config entry exists), config-defined agents and hidden ones. Reorder with ↑/↓ buttons → `POST /config/agent-order {file, agents: [names…]}` (a config-file select picks where pure built-ins get their `{order}` entries); the composer dropdown and Tab cycle follow the same order. Edit (including built-ins): name (fixed), description, model (`provider/model`), mode (subagent/primary/all), system prompt (empty on a built-in keeps the built-in prompt), hidden checkbox, tool-group checkboxes (all checked = no restriction, nothing written) → `PUT /config/agent/{name} {file, entry}` (entry edited in place; unknown fields preserved; a built-in without an entry writes a new override to the chosen file). Remove: config agents `DELETE /config/agent/{id}?file=…`; overridden built-ins the same (restores the built-in); pure built-ins are hidden/unhidden via `PUT /config/agent/{name} {file, entry: {hidden: true|false}}`. After any write, re-fetch `GET /agent`.
- **MCP:** servers from `GET /config/entries` (`mcp` section) merged with live state from `GET /mcp` — status dot (connected/connecting/failed/disabled), type badge, tool count and the qualified `<server>_<tool>` list, config-file path. Failed servers offer **Reconnect** (`POST /mcp/{name}/reconnect`). Add/Edit form: name, type (remote = streamable HTTP with URL + headers; local = stdio command + environment), enabled checkbox, target config file → `PUT /config/mcp/{name} {file, entry}` (whole-entry replace; unknown fields preserved). Remove: `DELETE /config/mcp/{name}?file=…` with confirm. The dialog refreshes on `mcp.updated`.
- After any config write, re-fetch `GET /provider` (and auto-pick a default model if none is selected — preferring the globally last-selected one).

### 15.11 Extras

- **Speech-to-text (optional but expected):** mic button in the composer; click-to-record, click-again-to-stop; transcription appended to the draft. The reference implementation uses transformers.js (ONNX, NVIDIA Parakeet) in a module worker served from `/stt/`; long recordings are decoded in silence-aligned ~25 s segments (the worker splits at the quietest point near each boundary, so no words are clipped) with `decode-progress` messages driving the dock. Capture goes through an AudioWorklet whose (silent) output is routed through a zero-gain node into the destination — engines only pull nodes reachable from the destination, and a zero-output capture node is never processed on some of them. Dock states: downloading (progress + cancel), recording (timer), decoding (segment progress). Requires a secure context. A new UI may omit STT or swap the engine, but the mic dock states are the UX baseline.
- **Notifications:** completion sound (`/notification.mp3`) played when a top-level session goes idle after being busy — **unlocked by the first user gesture** (browser autoplay policy) and suppressed for ~10s after a user-initiated abort. No desktop notifications: instead a **tab progress indicator** (animated favicon + spinner in `document.title` while the current session runs; amber dot when other sessions work; red dot on error).
- **Animated background (optional):** canvas aurora + dot grid + vignette behind the app; full strength on the landing view, dimmed elsewhere; pausable (`visibilitychange`), static under `prefers-reduced-motion`, theme-aware.
- **Keyboard:** Enter/Shift+Enter (send/newline), Escape (abort / close menus/modals), command-menu arrows, middle-click tab close. No global hotkey layer required.
- **Toasts:** bottom-right stack for errors and confirmations (e.g. abort requests).

### 15.12 State, reconnection & performance requirements

- **Boot sequence:** health check (`GET /global/health`, with a "Cannot reach Intellexor server" fallback page) → `GET /path` → `GET /vcs` → `GET /session` (filter out subagents) → restore tabs & last session → `GET /alarm` → `GET /session/status` → `GET /permission` → `GET /question` → `GET /provider` → `GET /command` → connect SSE → route.
- **SSE:** one directory-scoped stream (`GET /event?directory=…`) plus a global stream (`GET /global/event`) for cross-workspace activity dots. `EventSource` auto-reconnects; on `server.connected` the client must refetch `GET /session/status` and re-render everything so indicators recover after downtime.
- **State model:** a single in-memory store keyed by session id (`{order, info, parts}` per session) is sufficient; rendering may be full-rebuild per view, **but** streaming text should be patched in place (throttled ~120ms) and re-renders must preserve composer focus/caret, open menus, contenteditable edits, and unsaved drafts.
- **Markdown cache:** memoize rendered markdown (the reference uses an LRU of ~400 entries) — long sessions re-render often.
- **Timezone:** send an `X-Timezone` header with API calls (the server uses it for scheduling display).

### 15.13 Feature-parity checklist

A new UI is feature-complete when all of the following are true:

- [ ] Landing view with lazy session creation; chat view; read-only subagent view
- [ ] Workspace tabs (switch without reload, unseen dots) and session tabs (all five indicators, pending-tab promotion, middle-click close, right-click rename)
- [ ] Composer: drafts per session, attachments + paste, `!` shell mode, `/` command menu with args, agent & model pickers, send/stop toggle, Escape-to-abort
- [ ] Timeline: streaming deltas (throttled), markdown + sanitized code blocks with copy, reasoning rows, per-tool rows with lazy bodies and diffs, thinking/retry/compaction indicators, autoscroll + jump-to-latest, 100-unit window with out-of-order protection
- [ ] Message actions: copy, revert (+ banner/restore), fork
- [ ] Session: create/rename/archive/delete, day-grouped sidebar with status dots, context/cost ring + popover, export/import
- [ ] Docks: permission (Deny/Allow once/Allow always), question wizard with dismiss, todos with clear
- [ ] Board: 6 columns (planning/open/inprogress/blocked/review/done), drag & drop with insert-before, add-card inline + modal with attachments, edit/delete, Start/Schedule/View/Resume, blocked-count attention badges, link pills + SVG link lines, watchers, collapse, export/import (merge/replace), orchestrator chat column
- [ ] Cron tab: rows with running indicator, pause/play, live spec validation via preview endpoint, create/edit/delete
- [ ] Alarms: ⏰ indicators, alarm list modal with countdowns, trigger-now, scheduled-message modal
- [ ] Settings: theme + background toggles, provider/model/agent CRUD against the config endpoints
- [ ] SSE reconnection recovery on `server.connected`; global stream for workspace dots
- [ ] Sound notification with gesture unlock + abort suppression; tab progress indicator
- [ ] Responsive down to phone widths; `prefers-reduced-motion` honored
- [ ] Works from any host/port with `?directory=` routing and relative URLs; compiles into the binary via `web/embed.go`
