package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Intellexie/intellexor/internal/app"
	"github.com/Intellexie/intellexor/internal/board"
	"github.com/Intellexie/intellexor/internal/session"
	"github.com/Intellexie/intellexor/internal/util"
)

func (s *Server) listSessions(w http.ResponseWriter, r *http.Request) *apiError {
	in := s.Instance(directoryOf(r))
	merged := mergedConfig(in.Directory)
	scope := r.URL.Query().Get("scope")
	list := in.Mgr.List(in.Directory, scope == "project", projectIDOf(in.Directory))
	out := make([]*session.Session, 0, len(list))
	for _, sess := range list {
		if sess.ParentID != "" && r.URL.Query().Get("roots") == "true" {
			continue
		}
		cp := *sess
		if cp.Model == nil && merged.Model != "" {
			// leave unset like opencode
		}
		out = append(out, &cp)
	}
	writeJSON(w, 200, out)
	return nil
}

func (s *Server) createSession(w http.ResponseWriter, r *http.Request) *apiError {
	in := s.Instance(directoryOf(r))
	var body struct {
		ParentID string `json:"parentID"`
		Title    string `json:"title"`
		Agent    string `json:"agent"`
		Model    *struct {
			ID         string `json:"id"`
			ProviderID string `json:"providerID"`
			Variant    string `json:"variant"`
		} `json:"model"`
		Metadata map[string]any `json:"metadata"`
	}
	if err := decodeBody(r, &body); err != nil {
		return err
	}
	sess := &session.Session{
		ProjectID: projectIDOf(in.Directory),
		Directory: in.Directory,
		Title:     body.Title,
		Agent:     body.Agent,
		Metadata:  body.Metadata,
	}
	if body.ParentID != "" {
		sess.ParentID = body.ParentID
		if sess.Title == "" {
			sess.Title = "Child session - " + time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
		}
	}
	if body.Model != nil {
		sess.Model = &session.ModelRef{ID: body.Model.ID, ProviderID: body.Model.ProviderID, Variant: body.Model.Variant}
	}
	if err := in.Mgr.Create(sess); err != nil {
		return badRequest(err.Error())
	}
	in.Hub.Publish("session.created", map[string]any{"sessionID": sess.ID, "info": *sess})
	in.Hub.Publish("session.updated", map[string]any{"sessionID": sess.ID, "info": *sess})
	writeJSON(w, 200, sess)
	return nil
}

func (s *Server) getSession(w http.ResponseWriter, r *http.Request) *apiError {
	in, sess, err := s.resolveSession(r, r.PathValue("sessionID"))
	_ = in
	if err != nil {
		return err
	}
	writeJSON(w, 200, sess)
	return nil
}

func (s *Server) deleteSession(w http.ResponseWriter, r *http.Request) *apiError {
	in, sess, err := s.resolveSession(r, r.PathValue("sessionID"))
	if err != nil {
		return err
	}
	if err := in.DeleteSession(sess); err != nil {
		return badRequest(err.Error())
	}
	// Detach any card still linked to the deleted session, so no card keeps
	// pointing at a conversation that no longer exists (a stale View button,
	// and a card that could not be started again). A board broadcast makes
	// connected clients drop the stale link.
	if _, err := board.DetachSession(sess.ProjectID, sess.ID); err == nil {
		in.Hub.Publish("board.updated", map[string]any{"directory": in.Directory})
	}
	in.Hub.Publish("session.deleted", map[string]any{"sessionID": sess.ID, "info": *sess})
	writeTrue(w)
	return nil
}

func (s *Server) patchSession(w http.ResponseWriter, r *http.Request) *apiError {
	in, sess, err := s.resolveSession(r, r.PathValue("sessionID"))
	if err != nil {
		return err
	}
	var body struct {
		Title      *string                   `json:"title"`
		Metadata   map[string]any            `json:"metadata"`
		Permission *[]session.PermissionRule `json:"permission"`
		Time       *struct {
			Archived *int64 `json:"archived"`
		} `json:"time"`
	}
	if err := decodeBody(r, &body); err != nil {
		return err
	}
	mutate := func(u *session.Session) {
		if body.Title != nil {
			u.Title = *body.Title
		}
		if body.Metadata != nil {
			u.Metadata = body.Metadata
		}
		if body.Permission != nil {
			merged := map[string]session.PermissionRule{}
			var order []string
			for _, r := range u.Permission {
				k := r.Permission + "\x00" + r.Pattern
				if _, ok := merged[k]; !ok {
					order = append(order, k)
				}
				merged[k] = r
			}
			for _, r := range *body.Permission {
				k := r.Permission + "\x00" + r.Pattern
				if _, ok := merged[k]; !ok {
					order = append(order, k)
				}
				merged[k] = r
			}
			var out []session.PermissionRule
			for _, k := range order {
				out = append(out, merged[k])
			}
			u.Permission = out
		}
	}
	if body.Time != nil && body.Time.Archived != nil {
		updated, err := in.ArchiveSession(sess, *body.Time.Archived, mutate)
		if err != nil {
			return badRequest(err.Error())
		}
		sess = updated
	} else {
		updated, err := in.Mgr.Update(sess.ID, mutate)
		if err != nil {
			return badRequest(err.Error())
		}
		sess = updated
	}
	in.Hub.Publish("session.updated", map[string]any{"sessionID": sess.ID, "info": *sess})
	writeJSON(w, 200, sess)
	return nil
}

func (s *Server) sessionChildren(w http.ResponseWriter, r *http.Request) *apiError {
	in, sess, err := s.resolveSession(r, r.PathValue("sessionID"))
	if err != nil {
		return err
	}
	children := in.Mgr.Children(sess.ID)
	if children == nil {
		children = []*session.Session{}
	}
	writeJSON(w, 200, children)
	return nil
}

func (s *Server) sessionTodo(w http.ResponseWriter, r *http.Request) *apiError {
	in, sess, err := s.resolveSession(r, r.PathValue("sessionID"))
	if err != nil {
		return err
	}
	var todos []map[string]any
	_ = in.Mgr.ReadKV("todo", sess.ID, &todos)
	if todos == nil {
		todos = []map[string]any{}
	}
	writeJSON(w, 200, todos)
	return nil
}

// sessionTodoDelete clears the session's todo list and notifies all connected
// clients so their docks re-render.
func (s *Server) sessionTodoDelete(w http.ResponseWriter, r *http.Request) *apiError {
	in, sess, err := s.resolveSession(r, r.PathValue("sessionID"))
	if err != nil {
		return err
	}
	todos := []map[string]any{}
	if err := in.Mgr.WriteKV("todo", sess.ID, todos); err != nil {
		return badRequest(err.Error())
	}
	in.Hub.Publish("todo.updated", map[string]any{"sessionID": sess.ID, "todos": todos})
	writeJSON(w, 200, todos)
	return nil
}

func (s *Server) sessionDiff(w http.ResponseWriter, r *http.Request) *apiError {
	in, sess, err := s.resolveSession(r, r.PathValue("sessionID"))
	if err != nil {
		return err
	}
	var diffs []session.FileDiff
	_ = in.Mgr.ReadKV("session_diff", sess.ID, &diffs)
	if diffs == nil {
		diffs = []session.FileDiff{}
	}
	writeJSON(w, 200, diffs)
	return nil
}

// sessionWorktreeDiff returns the diff of the session's isolated worktree
// against its base ref — the same per-file shape as /vcs/diff, but computed
// inside the worktree and including uncommitted changes. Only sessions
// running in a git worktree (isolation enabled) have one.
func (s *Server) sessionWorktreeDiff(w http.ResponseWriter, r *http.Request) *apiError {
	_, sess, err := s.resolveSession(r, r.PathValue("sessionID"))
	if err != nil {
		return err
	}
	if sess.Worktree == nil || sess.Worktree.Path == "" {
		return badRequest("session is not running in a git worktree")
	}
	base := sess.Worktree.Base
	if base == "" {
		base = "HEAD"
	}
	b, gerr := git(sess.Worktree.Path, "diff", "--unified="+ctxOr(r.URL.Query().Get("context")), base)
	if gerr != nil {
		return badRequest("worktree diff failed: " + gerr.Error())
	}
	out := []map[string]any{}
	for _, f := range splitFileDiffs(b) {
		add, del := countDiff(f)
		out = append(out, map[string]any{
			"file":      filepath.Join(sess.Worktree.Path, filepathFromPatch(f)),
			"patch":     f,
			"additions": add,
			"deletions": del,
		})
	}
	writeJSON(w, 200, out)
	return nil
}

func (s *Server) sessionMessages(w http.ResponseWriter, r *http.Request) *apiError {
	in, sess, err := s.resolveSession(r, r.PathValue("sessionID"))
	if err != nil {
		return err
	}
	// optional ?limit=N returns only the last N display units — a user prompt,
	// response text, thinking block or tool call each count as one, whole
	// messages are kept (the web UI uses this to keep long sessions snappy);
	// absent means everything. ?before=<messageID> turns the limit into a
	// lazy-history page: up to N display units strictly older than that
	// message, for the UI's scroll-to-top loading. An empty response means
	// the beginning of the visible history has been reached.
	var msgs []session.WithParts
	var err2 error
	if v := r.URL.Query().Get("before"); v != "" {
		limit := 0
		if v := r.URL.Query().Get("limit"); v != "" {
			limit, err2 = strconv.Atoi(v)
			if err2 != nil || limit <= 0 {
				return badRequest("invalid limit")
			}
		}
		msgs, _, err2 = in.Mgr.LoadMessagesBefore(sess, v, limit)
	} else if v := r.URL.Query().Get("limit"); v != "" {
		limit, perr := strconv.Atoi(v)
		if perr != nil || limit <= 0 {
			return badRequest("invalid limit")
		}
		msgs, err2 = in.Mgr.LoadMessagesTail(sess, limit)
	} else {
		msgs, err2 = in.Mgr.LoadMessages(sess)
	}
	if err2 != nil {
		return badRequest(err2.Error())
	}
	if msgs == nil {
		msgs = []session.WithParts{}
	}
	writeJSON(w, 200, msgs)
	return nil
}

func (s *Server) sessionStatus(w http.ResponseWriter, r *http.Request) *apiError {
	in := s.Instance(directoryOf(r))
	writeJSON(w, 200, in.Statuses())
	return nil
}

func (s *Server) abortSession(w http.ResponseWriter, r *http.Request) *apiError {
	in, sess, err := s.resolveSession(r, r.PathValue("sessionID"))
	if err != nil {
		return err
	}
	in.Abort(sess.ID)
	writeTrue(w)
	return nil
}

func (s *Server) sessionMessage(w http.ResponseWriter, r *http.Request) *apiError {
	in, sess, err := s.resolveSession(r, r.PathValue("sessionID"))
	if err != nil {
		return err
	}
	var in2 app.PromptInput
	if e := decodeBody(r, &in2); e != nil {
		return e
	}
	if len(in2.Parts) == 0 {
		return badRequest("parts are required")
	}
	// a composer-driven prompt: its model/variant pick updates the global
	// last-selected model, and explicit input resolves a blocked card
	in2.UserPick = true
	in2.UserInput = true
	wp, perr := in.Prompt(sess, in2)
	if perr != nil {
		return badRequest(perr.Error())
	}
	writeJSON(w, 200, wp)
	return nil
}

func (s *Server) sessionPromptAsync(w http.ResponseWriter, r *http.Request) *apiError {
	in, sess, err := s.resolveSession(r, r.PathValue("sessionID"))
	if err != nil {
		return err
	}
	var in2 app.PromptInput
	if e := decodeBody(r, &in2); e != nil {
		return e
	}
	if len(in2.Parts) == 0 {
		return badRequest("parts are required")
	}
	// a composer-driven prompt: its model/variant pick updates the global
	// last-selected model, and explicit input resolves a blocked card
	in2.UserPick = true
	in2.UserInput = true
	go func() {
		_, _ = in.Prompt(sess, in2)
	}()
	w.WriteHeader(204)
	return nil
}

// sessionRetry resumes the failed assistant turn identified by messageID.
// The original user message and its parts are reused, not saved again.
func (s *Server) sessionRetry(w http.ResponseWriter, r *http.Request) *apiError {
	in, sess, err := s.resolveSession(r, r.PathValue("sessionID"))
	if err != nil {
		return err
	}
	var body struct {
		MessageID string `json:"messageID"`
	}
	if e := decodeBody(r, &body); e != nil {
		return e
	}
	if body.MessageID == "" {
		return badRequest("messageID is required")
	}
	if err := in.RetryAsync(sess, body.MessageID); err != nil {
		return badRequest(err.Error())
	}
	w.WriteHeader(204)
	return nil
}

func (s *Server) sessionShell(w http.ResponseWriter, r *http.Request) *apiError {
	in, sess, err := s.resolveSession(r, r.PathValue("sessionID"))
	if err != nil {
		return err
	}
	var body struct {
		Command string `json:"command"`
		Agent   string `json:"agent"`
	}
	if e := decodeBody(r, &body); e != nil {
		return e
	}
	cmd := "!" + body.Command
	raw, _ := json.Marshal(map[string]any{"type": "text", "text": cmd})
	_, perr := in.Prompt(sess, app.PromptInput{Agent: body.Agent, UserInput: true, Parts: []json.RawMessage{raw}})
	if perr != nil {
		return badRequest(perr.Error())
	}
	msgs, _ := in.Mgr.LoadMessages(sess)
	for j := len(msgs) - 1; j >= 0; j-- {
		if _, ok := msgs[j].Info.(session.AssistantMessage); ok {
			writeJSON(w, 200, msgs[j])
			return nil
		}
	}
	writeJSON(w, 200, session.WithParts{})
	return nil
}

func (s *Server) sessionCommand(w http.ResponseWriter, r *http.Request) *apiError {
	in, sess, err := s.resolveSession(r, r.PathValue("sessionID"))
	if err != nil {
		return err
	}
	_ = sess
	var body struct {
		Command   string `json:"command"`
		Arguments string `json:"arguments"`
		Agent     string `json:"agent"`
		Model     string `json:"model"`
	}
	if e := decodeBody(r, &body); e != nil {
		return e
	}
	merged := mergedConfig(in.Directory)
	template, cmdAgent, ok := resolveCommand(body.Command, merged.Commands)
	if !ok && body.Command == "compact" {
		// built-in action command: summarize the session now (opencode /compact)
		wp, cerr := in.Compact(sess, "", "")
		if cerr != nil {
			return badRequest(cerr.Error())
		}
		in.Hub.Publish("command.executed", map[string]any{"name": body.Command, "sessionID": sess.ID, "arguments": body.Arguments})
		writeJSON(w, 200, wp)
		return nil
	}
	if !ok {
		return notFound("Command not found: " + body.Command)
	}
	template = strings.ReplaceAll(template, "${path}", in.Directory)
	text := strings.ReplaceAll(template, "$ARGUMENTS", body.Arguments)
	for i, arg := range strings.Fields(body.Arguments) {
		text = strings.ReplaceAll(text, fmt.Sprintf("$%d", i+1), arg)
	}
	raw, _ := json.Marshal(map[string]any{"type": "text", "text": text})
	agent := cmdAgent
	if body.Agent != "" {
		agent = body.Agent
	}
	_, perr := in.Prompt(sess, app.PromptInput{Agent: agent, UserInput: true, Parts: []json.RawMessage{raw}})
	if perr != nil {
		return badRequest(perr.Error())
	}
	in.Hub.Publish("command.executed", map[string]any{"name": body.Command, "sessionID": sess.ID, "arguments": body.Arguments})
	msgs, _ := in.Mgr.LoadMessages(sess)
	for j := len(msgs) - 1; j >= 0; j-- {
		if _, ok := msgs[j].Info.(session.AssistantMessage); ok {
			writeJSON(w, 200, msgs[j])
			return nil
		}
	}
	writeJSON(w, 200, session.WithParts{})
	return nil
}

func (s *Server) sessionSummarize(w http.ResponseWriter, r *http.Request) *apiError {
	// opencode v1 shape: POST /session/:id/summarize {providerID, modelID}
	in, sess, err := s.resolveSession(r, r.PathValue("sessionID"))
	if err != nil {
		return err
	}
	var body struct {
		ProviderID string `json:"providerID"`
		ModelID    string `json:"modelID"`
	}
	if e := decodeBody(r, &body); e != nil {
		return e
	}
	wp, cerr := in.Compact(sess, body.ProviderID, body.ModelID)
	if cerr != nil {
		return badRequest(cerr.Error())
	}
	writeJSON(w, 200, wp)
	return nil
}

func (s *Server) sessionInit(w http.ResponseWriter, r *http.Request) *apiError {
	writeTrue(w)
	return nil
}

func (s *Server) sessionFork(w http.ResponseWriter, r *http.Request) *apiError {
	in, sess, err := s.resolveSession(r, r.PathValue("sessionID"))
	if err != nil {
		return err
	}
	var body struct {
		MessageID string `json:"messageID"`
	}
	if e := decodeBody(r, &body); e != nil {
		return e
	}
	dup, ferr := in.Fork(sess, body.MessageID)
	if ferr != nil {
		return badRequest(ferr.Error())
	}
	writeJSON(w, 200, dup)
	return nil
}

// exportSession streams the full session (info + every message with all
// parts + todo/diff state) as a downloadable JSON document.
func (s *Server) exportSession(w http.ResponseWriter, r *http.Request) *apiError {
	in, sess, err := s.resolveSession(r, r.PathValue("sessionID"))
	if err != nil {
		return err
	}
	payload, xerr := in.ExportSession(sess)
	if xerr != nil {
		return badRequest(xerr.Error())
	}
	name := sess.Slug
	if name == "" {
		name = sess.ID
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="intellexor-session-%s.json"`, name))
	writeJSON(w, 200, payload)
	return nil
}

// importSession creates a brand-new session from an exported JSON document
// (no session id involved): the payload's messages, tool calls and parts are
// written under a fresh session in the request's directory.
func (s *Server) importSession(w http.ResponseWriter, r *http.Request) *apiError {
	in := s.Instance(directoryOf(r))
	var payload app.ExportPayload
	if e := decodeBody(r, &payload); e != nil {
		return e
	}
	dup, ierr := in.ImportSession(&payload)
	if ierr != nil {
		return badRequest(ierr.Error())
	}
	writeJSON(w, 200, dup)
	return nil
}

func (s *Server) deleteSessionMessage(w http.ResponseWriter, r *http.Request) *apiError {
	in, sess, err := s.resolveSession(r, r.PathValue("sessionID"))
	if err != nil {
		return err
	}
	mid := r.PathValue("messageID")
	if err := in.Mgr.DeleteMessage(sess, mid); err != nil {
		return notFound("Message not found: " + mid)
	}
	in.Hub.Publish("message.removed", map[string]any{"sessionID": sess.ID, "messageID": mid})
	writeTrue(w)
	return nil
}

func (s *Server) deleteSessionPart(w http.ResponseWriter, r *http.Request) *apiError {
	in, sess, err := s.resolveSession(r, r.PathValue("sessionID"))
	if err != nil {
		return err
	}
	mid := r.PathValue("messageID")
	pid := r.PathValue("partID")
	if err := in.Mgr.DeletePart(sess, mid, pid); err != nil {
		return notFound("Part not found: " + pid)
	}
	in.Hub.Publish("message.part.removed", map[string]any{"sessionID": sess.ID, "messageID": mid, "partID": pid})
	writeTrue(w)
	return nil
}

func (s *Server) revertSession(w http.ResponseWriter, r *http.Request) *apiError {
	in, sess, err := s.resolveSession(r, r.PathValue("sessionID"))
	if err != nil {
		return err
	}
	var body struct {
		MessageID string `json:"messageID"`
		PartID    string `json:"partID"`
	}
	if e := decodeBody(r, &body); e != nil {
		return e
	}
	if body.MessageID == "" {
		return badRequest("messageID is required")
	}
	updated, rerr := in.Revert(sess, body.MessageID)
	if rerr != nil {
		return badRequest(rerr.Error())
	}
	writeJSON(w, 200, updated)
	return nil
}

func (s *Server) unrevertSession(w http.ResponseWriter, r *http.Request) *apiError {
	in, sess, err := s.resolveSession(r, r.PathValue("sessionID"))
	if err != nil {
		return err
	}
	updated, rerr := in.Unrevert(sess)
	if rerr != nil {
		return badRequest(rerr.Error())
	}
	writeJSON(w, 200, updated)
	return nil
}

func (s *Server) shareSession(w http.ResponseWriter, r *http.Request) *apiError {
	_, _, err := s.resolveSession(r, r.PathValue("sessionID"))
	if err != nil {
		return err
	}
	return &apiError{500, "NamedError.Unknown", map[string]any{"message": "sharing is not available in Intellexor"}}
}

func (s *Server) unreferenced() { _ = util.Now }
