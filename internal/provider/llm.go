package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

type ContentBlock struct {
	Type      string          `json:"type"` // text | thinking | tool_use | tool_result | image
	Text      string          `json:"text,omitempty"`
	Thinking  string          `json:"thinking,omitempty"`
	Signature string          `json:"signature,omitempty"`
	ID        string          `json:"id,omitempty"`     // tool call id (tool_use) / result ref
	Name      string          `json:"name,omitempty"`   // tool name
	Input     json.RawMessage `json:"input,omitempty"`  // tool_use args
	Output    string          `json:"output,omitempty"` // tool_result text
	IsError   bool            `json:"is_error,omitempty"`
	MediaType string          `json:"media_type,omitempty"` // image
	Data      string          `json:"data,omitempty"`       // image base64
}

type Msg struct {
	Role    string         `json:"role"` // user | assistant
	Content []ContentBlock `json:"content"`
}

type ToolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

type Usage struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	Reasoning  float64 `json:"reasoning"`
	CacheRead  float64 `json:"cache_read"`
	CacheWrite float64 `json:"cache_write"`
}

type Request struct {
	Model     string
	System    string
	Messages  []Msg
	Tools     []ToolDef
	MaxTokens int
	// Temperature is nil when unset (providers then apply their own default).
	Temperature *float64
	// Reasoning asks the provider for thinking/reasoning output (model-level
	// capability flag). Effort is the per-message thinking-effort level —
	// canonical values "minimal" | "low" | "medium" | "high", normalized by
	// EffortFromVariant; "" means the provider default (medium).
	Reasoning bool
	Effort    string
	// Extra is merged into the request body (model.options, e.g.
	// thinking_token_budget). Only the OpenAI builder merges it.
	Extra map[string]any
}

// EffortFromVariant normalizes a per-message variant string into a canonical
// reasoning-effort level. Recognized aliases (case-insensitive): minimal/min/
// none/off/0, low/1, medium/default/normal/2, high/max/ultra/3. Anything else
// — including an empty variant — maps to "medium", the level every provider
// used before variants were wired through.
func EffortFromVariant(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "minimal", "min", "none", "off", "0":
		return "minimal"
	case "low", "1":
		return "low"
	case "high", "max", "maximum", "ultra", "3":
		return "high"
	}
	// "", "medium", "default", "normal", "2" and anything unrecognized
	return "medium"
}

type StreamError struct {
	Message      string `json:"message"`
	StatusCode   int    `json:"statusCode,omitempty"`
	IsRetryable  bool   `json:"isRetryable"`
	ResponseBody string `json:"responseBody,omitempty"`
}

func (e *StreamError) Error() string { return e.Message }

type StreamEvent struct {
	Type   string // text-start | text-delta | text-end | reasoning-start | reasoning-delta | reasoning-end | tool-call | finish | error
	ID     string
	Name   string
	Text   string
	Input  json.RawMessage
	Finish string
	Usage  *Usage
	Err    *StreamError
}

type Client struct {
	Resolved *Resolved
}

func (r *Resolved) Client() *Client { return &Client{Resolved: r} }

// SetStreamIdleTimeoutForTest overrides the idle window (tests only; the app
// test suites are not parallel, so a plain var write is fine).
func SetStreamIdleTimeoutForTest(d time.Duration) { streamIdleTimeout = d }

// streamIdle is the idle-watchdog window for this provider's streams. Local
// runtimes are exempt: a cold ollama/lmstudio model load makes no bytes for
// minutes and looks exactly like a stalled connection. Everything else gets
// the default, so a hung proxy or silently-dropped connection errors out
// (retryable) instead of freezing the agent loop forever.
func (c *Client) streamIdle() time.Duration {
	switch c.Resolved.ID {
	case "ollama", "lmstudio":
		return 0
	}
	return streamIdleTimeout
}

type httpError struct {
	status int
	body   string
}

func (h *httpError) Error() string {
	return fmt.Sprintf("HTTP %d: %s", h.status, truncate(h.body, 2000))
}

func isRetryable(status int) bool {
	// status 0 means a transport-level failure (connection refused, DNS
	// failure, timeout, reset) — no HTTP response was ever received. These
	// are always retryable: the endpoint may just be temporarily down.
	if status == 0 {
		return true
	}
	return status == 408 || status == 409 || status == 429 || status >= 500
}

func toStreamError(err error) *StreamError {
	if se, ok := err.(*StreamError); ok {
		return se
	}
	if he, ok := err.(*httpError); ok {
		if he.status == 0 {
			// transport-level failure — no HTTP response was received.
			// The body is the raw Go net error (e.g. "dial tcp ...:
			// connect: connection refused"). Present it without the
			// confusing "status 0" prefix.
			return &StreamError{
				Message:      "Connection failed: " + truncate(he.body, 500),
				StatusCode:   0,
				IsRetryable:  true,
				ResponseBody: truncate(he.body, 2000),
			}
		}
		return &StreamError{
			Message:      fmt.Sprintf("Unexpected error, request failed with status %d: %s", he.status, truncate(he.body, 500)),
			StatusCode:   he.status,
			IsRetryable:  isRetryable(he.status),
			ResponseBody: truncate(he.body, 2000),
		}
	}
	msg := err.Error()
	return &StreamError{Message: msg, IsRetryable: strings.Contains(msg, "connection reset") || strings.Contains(msg, "connection refused") || strings.Contains(msg, "EOF")}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// Retry backoff for retryable stream failures: doubling from retryBaseDelay,
// capped at retryMaxDelay (5s, 10s, 20s, 40s, 80s, ..., 10m, 10m, ...). The
// retries are unbounded — a flaky or long-down provider is waited out
// indefinitely instead of failing the turn; only aborting the session
// (ctx.Done) ends the wait, and abort always wins over the backoff sleep.
var (
	retryBaseDelay = 5 * time.Second
	retryMaxDelay  = 10 * time.Minute
)

// SetRetryBackoffForTest overrides the backoff bounds (tests only; the app
// test suites are not parallel, so a plain var write is fine).
func SetRetryBackoffForTest(base, max time.Duration) {
	retryBaseDelay, retryMaxDelay = base, max
}

// Backoff exposes the retry delay schedule to the app-level step retry. A
// mid-stream failure (after partial output was forwarded) cannot be retried
// inside Stream without duplicating the text already on the wire, so the
// prompt loop retries the whole step and reuses this schedule.
func Backoff(attempt int) time.Duration { return backoff(attempt) }

// backoff returns the wait before retry after the given 1-based attempt.
// Doubled multiplicatively but clamped, so it is overflow-safe for any
// attempt count.
func backoff(attempt int) time.Duration {
	delay := retryBaseDelay
	for i := 1; i < attempt && delay < retryMaxDelay; i++ {
		delay *= 2
	}
	if delay > retryMaxDelay {
		delay = retryMaxDelay
	}
	return delay
}

// Stream runs the request with retries, invoking onRetry(attempt, err, next
// time) before each backoff sleep.
//
// The protocol handlers do their HTTP work in a background goroutine and
// report failures as "error" events, so the retry loop pumps each attempt's
// channel: a retryable error is retried with exponential backoff (5s
// doubling, capped at 10m) as long as nothing has been forwarded to the
// consumer yet. Once partial output was streamed, a retry would replay and
// duplicate it, so the error is passed through instead (the app-level step
// retry takes over — see internal/app/prompt.go). The retries never give up
// on their own: only success, a non-retryable error, an error after partial
// output, or an aborted request (abort always wins over the backoff sleep)
// end the loop.
func (c *Client) Stream(ctx context.Context, req Request, onRetry func(attempt int, err *StreamError, next time.Time)) (<-chan StreamEvent, error) {
	out := make(chan StreamEvent, 256)
	go func() {
		defer close(out)
		for attempt := 1; ; attempt++ {
			var last *StreamError
			ch, err := c.streamOnce(ctx, req)
			if err != nil {
				// synchronous failure (request build): nothing was streamed
				last = toStreamError(err)
				if !last.IsRetryable || ctx.Err() != nil {
					out <- StreamEvent{Type: "error", Err: last}
					return
				}
			} else {
				forwarded := false
				for ev := range ch {
					if ev.Type == "error" {
						if ev.Err != nil && ev.Err.IsRetryable && ctx.Err() == nil && !forwarded {
							last = ev.Err
							break
						}
						out <- ev
						return
					}
					forwarded = true
					out <- ev
				}
				if last == nil {
					return // clean finish: every event forwarded
				}
			}
			// retryable failure with nothing on the wire yet: back off and
			// retry — forever, until the endpoint recovers or the request
			// is aborted
			delay := backoff(attempt)
			if onRetry != nil {
				onRetry(attempt, last, time.Now().Add(delay))
			}
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				out <- StreamEvent{Type: "error", Err: &StreamError{Message: "Aborted", IsRetryable: false}}
				return
			case <-timer.C:
			}
		}
	}()
	return out, nil
}

func (c *Client) streamOnce(ctx context.Context, req Request) (<-chan StreamEvent, error) {
	switch c.Resolved.Protocol {
	case "anthropic":
		return c.streamAnthropic(ctx, req)
	case "gemini":
		return c.streamGemini(ctx, req)
	default:
		return c.streamOpenAI(ctx, req)
	}
}
