package app

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Intellexie/intellexor/internal/provider"
)

// A tool call delivered before an abnormal EOF must not be executed at all:
// the response never reached a valid finish, so executing it and retrying can
// repeat side effects. The provider remains healthy for unrelated requests;
// only the request carrying this turn's marker gets the truncated stream.
func TestToolCallThenAbnormalEOFDoesNotExecuteTool(t *testing.T) {
	provider.SetRetryBackoffForTest(time.Millisecond, 2*time.Millisecond)
	defer provider.SetRetryBackoffForTest(5*time.Second, 10*time.Minute)

	marker := "tool-eof-regression"
	countFile := filepath.Join(t.TempDir(), "count")
	var calls int32
	var mu sync.Mutex
	var requestBodies []string
	retried := make(chan struct{}, 1)
	h := func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "title generator") {
			respondEmptyStop(w)
			return
		}
		call := atomic.AddInt32(&calls, 1)
		if !strings.Contains(string(body), marker) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"healthy\"},\"finish_reason\":\"stop\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		mu.Lock()
		requestBodies = append(requestBodies, string(body))
		mu.Unlock()
		if call > 1 {
			select {
			case retried <- struct{}{}:
			default:
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		args, _ := json.Marshal(map[string]any{"command": "printf x >> " + countFile})
		chunk := map[string]any{"choices": []map[string]any{{
			"delta": map[string]any{"tool_calls": []map[string]any{{
				"index": 0, "id": "call_1", "type": "function",
				"function": map[string]any{"name": "bash", "arguments": string(args)},
			}}},
		}}}
		b, _ := json.Marshal(chunk)
		fmt.Fprintf(w, "data: %s\n\n", b)
		w.(http.Flusher).Flush()
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		conn.Close()
	}

	i, s := setupAbortTest(t, h)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = i.Prompt(s, textInput(marker))
	}()

	// On the broken ordering the first request executes the tool before the
	// error; on the fixed ordering the retry arrives without executing it.
	// Waiting for that retry makes the regression deterministic in both cases.
	select {
	case <-retried:
	case <-time.After(5 * time.Second):
		i.Abort(s.ID)
		t.Fatal("truncated tool-call response was not retried")
	}
	i.Abort(s.ID)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("prompt did not stop after abort")
	}
	b, err := os.ReadFile(countFile)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if len(b) != 0 {
		t.Fatalf("tool from an incomplete response was executed %d times", len(b))
	}
	mu.Lock()
	bodies := append([]string(nil), requestBodies...)
	mu.Unlock()
	if len(bodies) < 2 || !strings.Contains(bodies[1], marker) {
		t.Fatalf("retry did not preserve the original turn: %d requests", len(bodies))
	}
}
