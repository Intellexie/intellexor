package question

import (
	"context"
	"errors"
	"sync"

	"github.com/Intellexie/intellexor/internal/bus"
	"github.com/Intellexie/intellexor/internal/session"
	"github.com/Intellexie/intellexor/internal/util"
)

type Option struct {
	Label       string `json:"label"`
	Description string `json:"description"`
}

type Q struct {
	Question string   `json:"question"`
	Header   string   `json:"header"`
	Options  []Option `json:"options"`
	Multiple bool     `json:"multiple,omitempty"`
	Custom   *bool    `json:"custom,omitempty"`
}

type Request struct {
	ID        string               `json:"id"`
	SessionID string               `json:"sessionID"`
	Questions []Q                  `json:"questions"`
	Tool      *session.ToolCallRef `json:"tool,omitempty"`
}

// Change describes a committed change to a session's pending questions.
// Pending is the number still waiting after the change. Answered is true only
// for a user reply (not dismissal, cancellation or supersession). OnChange runs
// while the service lock is held, so notifications are serialized in mutation
// order. Implementations must not call back into the question service; the app
// callback only reads sessions and updates the board.
type Change struct {
	SessionID string
	Pending   int
	Answered  bool
}

type Service struct {
	mu      sync.Mutex
	hub     *bus.Hub
	pending map[string]*entry

	// OnChange lets the app reconcile a linked card's attention column with
	// the actual pending-question count without coupling this package to the
	// board package.
	OnChange func(Change)
}

type entry struct {
	req     Request
	runID   uint64
	answers chan [][]string
}

func New(hub *bus.Hub) *Service {
	return &Service{hub: hub, pending: map[string]*entry{}}
}

var RejectedError = errors.New("The user dismissed this question")

func (s *Service) Ask(ctx context.Context, sessionID string, questions []Q, tool *session.ToolCallRef) ([][]string, error) {
	return s.AskRun(ctx, sessionID, 0, questions, tool)
}

// AskRun is Ask with the internal prompt generation that owns the question.
// The generation is deliberately not part of Request's wire payload; the app
// uses it to distinguish a parked question run from unrelated busy work.
func (s *Service) AskRun(ctx context.Context, sessionID string, runID uint64, questions []Q, tool *session.ToolCallRef) ([][]string, error) {
	req := Request{ID: util.ID("que"), SessionID: sessionID, Questions: questions, Tool: tool}
	e := &entry{req: req, runID: runID, answers: make(chan [][]string, 1)}
	s.mu.Lock()
	s.pending[req.ID] = e
	s.changedLocked(sessionID, false)
	s.mu.Unlock()
	s.hub.Publish("question.asked", map[string]any{"id": req.ID, "sessionID": sessionID, "questions": req.Questions, "tool": req.Tool})

	select {
	case <-ctx.Done():
		s.reject(req.ID)
		return nil, ctx.Err()
	case a := <-e.answers:
		if a == nil {
			return nil, RejectedError
		}
		return a, nil
	}
}

func (s *Service) Reply(id string, answers [][]string) error {
	s.mu.Lock()
	e, ok := s.pending[id]
	if ok {
		delete(s.pending, id)
		s.changedLocked(e.req.SessionID, true)
	}
	s.mu.Unlock()
	if !ok {
		return errors.New("Question not found")
	}
	e.answers <- answers
	s.hub.Publish("question.replied", map[string]any{"sessionID": e.req.SessionID, "requestID": id, "answers": answers})
	return nil
}

// Reject refuses the request: the blocked Ask returns RejectedError and the
// session ID of the refused request is returned so callers can stop the run
// (dismissing a question must not let the agent keep going).
func (s *Service) Reject(id string) (string, error) {
	return s.reject(id)
}

func (s *Service) reject(id string) (string, error) {
	s.mu.Lock()
	e, ok := s.pending[id]
	if ok {
		delete(s.pending, id)
		s.changedLocked(e.req.SessionID, false)
	}
	s.mu.Unlock()
	if !ok {
		return "", errors.New("Question not found")
	}
	e.answers <- nil
	s.hub.Publish("question.rejected", map[string]any{"sessionID": e.req.SessionID, "requestID": id})
	return e.req.SessionID, nil
}

// ResolveRun dismisses pending questions only when every one belongs to runID.
// It returns false without changing anything when another run or an untracked
// question is also pending.
func (s *Service) ResolveRun(sessionID string, runID uint64) bool {
	s.mu.Lock()
	var resolved []*entry
	for _, e := range s.pending {
		if e.req.SessionID != sessionID {
			continue
		}
		if runID == 0 || e.runID != runID {
			s.mu.Unlock()
			return false
		}
		resolved = append(resolved, e)
	}
	if len(resolved) == 0 {
		s.mu.Unlock()
		return false
	}
	for _, e := range resolved {
		delete(s.pending, e.req.ID)
	}
	s.changedLocked(sessionID, false)
	s.mu.Unlock()
	publishResolved(sessionID, resolved, s.hub)
	return true
}

func publishResolved(sessionID string, resolved []*entry, hub *bus.Hub) {
	for _, e := range resolved {
		e.answers <- nil
		hub.Publish("question.rejected", map[string]any{"sessionID": sessionID, "requestID": e.req.ID})
	}
}

// ResolveAll dismisses every pending question for sessionID and returns their
// IDs. It is used when explicit user input supersedes a blocked turn: the old
// run must be released before the new prompt can acquire the session lock.
func (s *Service) ResolveAll(sessionID string) []string {
	s.mu.Lock()
	var resolved []*entry
	for id, e := range s.pending {
		if e.req.SessionID != sessionID {
			continue
		}
		delete(s.pending, id)
		resolved = append(resolved, e)
	}
	if len(resolved) > 0 {
		s.changedLocked(sessionID, false)
	}
	s.mu.Unlock()
	ids := make([]string, 0, len(resolved))
	for _, e := range resolved {
		ids = append(ids, e.req.ID)
	}
	publishResolved(sessionID, resolved, s.hub)
	return ids
}

func (s *Service) Pending() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Request
	for _, e := range s.pending {
		out = append(out, e.req)
	}
	return out
}

// PendingFor returns the requests still waiting for one session.
func (s *Service) PendingFor(sessionID string) []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Request
	for _, e := range s.pending {
		if e.req.SessionID == sessionID {
			out = append(out, e.req)
		}
	}
	return out
}

// PendingRunIDs returns the internal run generations that still have pending
// questions for sessionID. A zero entry denotes a question asked outside a
// tracked prompt run.
func (s *Service) PendingRunIDs(sessionID string) []uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []uint64
	for _, e := range s.pending {
		if e.req.SessionID == sessionID {
			out = append(out, e.runID)
		}
	}
	return out
}

// Find returns the pending request with the given ID.
func (s *Service) Find(id string) (Request, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.pending[id]
	if !ok {
		return Request{}, false
	}
	return e.req, true
}

// changedLocked computes the remaining count and invokes OnChange while the
// service lock is held, preserving notification order with pending-map changes.
func (s *Service) changedLocked(sessionID string, answered bool) {
	n := 0
	for _, e := range s.pending {
		if e.req.SessionID == sessionID {
			n++
		}
	}
	if s.OnChange != nil {
		s.OnChange(Change{SessionID: sessionID, Pending: n, Answered: answered})
	}
}
