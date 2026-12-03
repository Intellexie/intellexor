// Package mcp implements a minimal Model Context Protocol client so servers
// configured in the "mcp" config section (opencode-compatible) can expose
// their tools to the model.
//
// Two transports are supported, mirroring opencode's config shapes:
//
//   - "local": the server command is spawned and spoken to over stdio
//     (newline-delimited JSON-RPC, per the MCP stdio transport spec).
//   - "remote": JSON-RPC over streamable HTTP (POST + optional SSE replies),
//     echoing the MCP-Session-Id header the server assigns on initialize.
//
// The Manager owns one connection per configured server, tracks its status
// and tool list, and is safe for concurrent use.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Intellexie/intellexor/internal/config"
)

const (
	// ProtocolVersion is the MCP revision this client speaks. Servers
	// negotiate down from it in the initialize response.
	ProtocolVersion = "2024-11-05"
	// initTimeout bounds the initialize handshake.
	initTimeout = 15 * time.Second
	// listTimeout bounds tools/list.
	listTimeout = 15 * time.Second
	// callTimeout bounds tools/call.
	callTimeout   = 120 * time.Second
	clientName    = "intellexor"
	clientVersion = "1.0.0"
)

// Tool is one tool advertised by a server (tools/list entry).
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
}

// Status is the connection state of one server.
type Status struct {
	Status string `json:"status"` // "connected" | "connecting" | "failed" | "disabled"
	Error  string `json:"error,omitempty"`
}

// ServerInfo is what GET /mcp reports per server.
type ServerInfo struct {
	Name   string              `json:"name"`
	Type   string              `json:"type"`
	Status Status              `json:"status"`
	Tools  []Tool              `json:"tools"`
	Config config.MCPServerCfg `json:"-"`
}

// ---- JSON-RPC plumbing ----

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcNotification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *rpcError       `json:"error"`
}

// transport is one live connection to an MCP server.
type transport interface {
	// request sends a JSON-RPC request and decodes the result into out.
	request(ctx context.Context, method string, params any, out any) error
	// notify sends a JSON-RPC notification (no reply expected).
	notify(ctx context.Context, method string, params any) error
	close() error
}

// ---- stdio transport ----

type stdioTransport struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	mu      sync.Mutex // serializes writes + pending map
	nextID  int64
	pending map[int64]chan *rpcResponse
	stderr  strings.Builder
}

func startStdio(ctx context.Context, cfg config.MCPServerCfg, dir string) (*stdioTransport, error) {
	if len(cfg.Command) == 0 {
		return nil, errors.New("local server needs a command")
	}
	cmd := exec.Command(cfg.Command[0], cfg.Command[1:]...)
	cmd.Dir = dir
	if cfg.Cwd != "" {
		if filepath.IsAbs(cfg.Cwd) {
			cmd.Dir = cfg.Cwd
		} else {
			cmd.Dir = filepath.Join(dir, cfg.Cwd)
		}
	}
	cmd.Env = append(os.Environ(), envList(cfg.Environment)...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting %s: %w", cfg.Command[0], err)
	}
	t := &stdioTransport{
		cmd:     cmd,
		stdin:   stdin,
		nextID:  1,
		pending: map[int64]chan *rpcResponse{},
	}
	go t.readLoop(stdout)
	go t.drainStderr(stderr)
	return t, nil
}

func envList(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	return out
}

func (t *stdioTransport) readLoop(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var resp rpcResponse
		if err := json.Unmarshal(line, &resp); err != nil {
			continue
		}
		t.mu.Lock()
		ch, ok := t.pending[resp.ID]
		if ok {
			delete(t.pending, resp.ID)
		}
		t.mu.Unlock()
		if ok {
			ch <- &resp
		}
	}
	// process died: fail every pending call so callers do not hang
	t.mu.Lock()
	for id, ch := range t.pending {
		ch <- &rpcResponse{ID: id, Error: &rpcError{Code: -1, Message: "MCP server process exited"}}
	}
	t.pending = map[int64]chan *rpcResponse{}
	t.mu.Unlock()
}

func (t *stdioTransport) drainStderr(r io.ReadCloser) {
	b, _ := io.ReadAll(io.LimitReader(r, 64*1024))
	t.stderr.Write(b)
}

func (t *stdioTransport) request(ctx context.Context, method string, params any, out any) error {
	t.mu.Lock()
	id := t.nextID
	t.nextID++
	ch := make(chan *rpcResponse, 1)
	t.pending[id] = ch
	b, err := json.Marshal(rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params})
	if err != nil {
		delete(t.pending, id)
		t.mu.Unlock()
		return err
	}
	if _, err := t.stdin.Write(append(b, '\n')); err != nil {
		delete(t.pending, id)
		t.mu.Unlock()
		return fmt.Errorf("writing to MCP server: %w", err)
	}
	t.mu.Unlock()
	select {
	case resp := <-ch:
		if resp.Error != nil {
			return fmt.Errorf("MCP %s: %s", method, resp.Error.Message)
		}
		if out != nil && len(resp.Result) > 0 {
			return json.Unmarshal(resp.Result, out)
		}
		return nil
	case <-ctx.Done():
		t.mu.Lock()
		delete(t.pending, id)
		t.mu.Unlock()
		return ctx.Err()
	}
}

func (t *stdioTransport) notify(_ context.Context, method string, params any) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	b, err := json.Marshal(rpcNotification{JSONRPC: "2.0", Method: method, Params: params})
	if err != nil {
		return err
	}
	_, err = t.stdin.Write(append(b, '\n'))
	return err
}

func (t *stdioTransport) close() error {
	// closing stdin signals the server to exit; then reap it
	_ = t.stdin.Close()
	done := make(chan struct{})
	go func() { _ = t.cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		_ = t.cmd.Process.Kill()
		<-done
	}
	return nil
}

// ---- streamable HTTP transport ----

type httpTransport struct {
	url     string
	headers map[string]string
	hc      *http.Client
	mu      sync.Mutex
	nextID  int64
	session string
}

func newHTTPTransport(cfg config.MCPServerCfg) *httpTransport {
	return &httpTransport{
		url:     cfg.URL,
		headers: cfg.Headers,
		hc:      &http.Client{Timeout: 0}, // per-request contexts bound timeouts
		nextID:  1,
	}
}

func (t *httpTransport) post(ctx context.Context, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", t.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range t.headers {
		req.Header.Set(k, v)
	}
	t.mu.Lock()
	sess := t.session
	t.mu.Unlock()
	if sess != "" {
		req.Header.Set("MCP-Session-Id", sess)
	}
	return t.hc.Do(req)
}

// decodeResponse extracts the JSON-RPC response from an HTTP reply, which is
// either a plain application/json body or an SSE stream whose data: lines
// carry the message.
func decodeResponse(resp *http.Response, out *rpcResponse) error {
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4*1024))
		return fmt.Errorf("MCP HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	ct := resp.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "text/event-stream") {
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
		for sc.Scan() {
			line := sc.Text()
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if payload == "" {
				continue
			}
			var r rpcResponse
			if err := json.Unmarshal([]byte(payload), &r); err != nil {
				continue
			}
			*out = r
			return nil
		}
		return errors.New("MCP SSE stream ended without a response")
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return errors.New("empty MCP response")
	}
	return json.Unmarshal(b, out)
}

func (t *httpTransport) request(ctx context.Context, method string, params any, out any) error {
	t.mu.Lock()
	id := t.nextID
	t.nextID++
	t.mu.Unlock()
	b, err := json.Marshal(rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params})
	if err != nil {
		return err
	}
	resp, err := t.post(ctx, b)
	if err != nil {
		return err
	}
	var r rpcResponse
	if err := decodeResponse(resp, &r); err != nil {
		return err
	}
	if sid := resp.Header.Get("MCP-Session-Id"); sid != "" {
		t.mu.Lock()
		t.session = sid
		t.mu.Unlock()
	}
	if r.Error != nil {
		return fmt.Errorf("MCP %s: %s", method, r.Error.Message)
	}
	if out != nil && len(r.Result) > 0 {
		return json.Unmarshal(r.Result, out)
	}
	return nil
}

func (t *httpTransport) notify(ctx context.Context, method string, params any) error {
	b, err := json.Marshal(rpcNotification{JSONRPC: "2.0", Method: method, Params: params})
	if err != nil {
		return err
	}
	resp, err := t.post(ctx, b)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
	return nil
}

func (t *httpTransport) close() error { return nil }

// ---- client: initialize + tools ----

type client struct {
	tr    transport
	tools []Tool
}

type initResult struct {
	ServerInfo struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	} `json:"serverInfo"`
}

type toolList struct {
	Tools []Tool `json:"tools"`
}

// connect performs the initialize handshake and lists tools.
func connect(ctx context.Context, tr transport) (*client, error) {
	ctx, cancel := context.WithTimeout(ctx, initTimeout)
	defer cancel()
	var ir initResult
	err := tr.request(ctx, "initialize", map[string]any{
		"protocolVersion": ProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": clientName, "version": clientVersion},
	}, &ir)
	if err != nil {
		return nil, err
	}
	if err := tr.notify(ctx, "notifications/initialized", nil); err != nil {
		return nil, err
	}
	c := &client{tr: tr}
	if err := c.listTools(ctx); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *client) listTools(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, listTimeout)
	defer cancel()
	var tl toolList
	if err := c.tr.request(ctx, "tools/list", map[string]any{}, &tl); err != nil {
		return err
	}
	c.tools = tl.Tools
	return nil
}

// CallTool invokes one tool and returns its text content. isError reports an
// MCP-level tool error (the text carries the server's message).
func (c *client) CallTool(ctx context.Context, name string, args json.RawMessage) (text string, isError bool, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	var params map[string]any
	if len(args) > 0 {
		var m map[string]any
		if json.Unmarshal(args, &m) == nil && m != nil {
			params = m
		}
	}
	var result struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StructuredContent any  `json:"structuredContent"`
		IsError           bool `json:"isError"`
	}
	if err := c.tr.request(ctx, "tools/call", map[string]any{"name": name, "arguments": params}, &result); err != nil {
		return "", false, err
	}
	var parts []string
	for _, p := range result.Content {
		if p.Text != "" {
			parts = append(parts, p.Text)
		}
	}
	text = strings.Join(parts, "\n")
	if result.StructuredContent != nil {
		if b, err := json.Marshal(result.StructuredContent); err == nil {
			text = string(b)
		}
	}
	return text, result.IsError, nil
}

func (c *client) close() error { return c.tr.close() }

// ---- manager ----

// Manager owns one connection per configured MCP server for an app instance.
type Manager struct {
	mu      sync.Mutex
	dir     string
	servers map[string]*serverConn
}

type serverConn struct {
	name   string
	cfg    config.MCPServerCfg
	status Status
	tools  []Tool
	cl     *client
}

// NewManager reads the merged config for dir and connects every enabled
// server in the background. Status changes are reported via onUpdate.
func NewManager(dir string, onUpdate func()) *Manager {
	m := &Manager{dir: dir, servers: map[string]*serverConn{}}
	m.Reload(onUpdate)
	return m
}

// Reload reconciles the live connections against the current config: new
// servers connect, removed ones close, changed ones reconnect, unchanged
// ones stay up.
func (m *Manager) Reload(onUpdate func()) {
	cfgs := config.Merge(m.dir).MCPServers()
	m.mu.Lock()
	// snapshot current state to compare
	type key struct{ typ, url, cmd, cwd string }
	sig := func(c config.MCPServerCfg) key {
		return key{c.Type, c.URL, strings.Join(c.Command, " "), c.Cwd}
	}
	var toClose []string
	for name, sc := range m.servers {
		cfg, ok := cfgs[name]
		if !ok || !cfg.On() || sig(cfg) != sig(sc.cfg) {
			toClose = append(toClose, name)
		}
	}
	for _, name := range toClose {
		sc := m.servers[name]
		delete(m.servers, name)
		if sc.cl != nil {
			go sc.cl.close()
		}
	}
	var toStart []string
	var toStartCfg []config.MCPServerCfg
	for name, cfg := range cfgs {
		if !cfg.On() {
			if _, ok := m.servers[name]; !ok {
				m.servers[name] = &serverConn{name: name, cfg: cfg, status: Status{Status: "disabled"}}
			}
			continue
		}
		if sc, ok := m.servers[name]; !ok || sig(sc.cfg) != sig(cfg) {
			toStart = append(toStart, name)
			toStartCfg = append(toStartCfg, cfg)
		}
	}
	m.mu.Unlock()

	for i, name := range toStart {
		cfg := toStartCfg[i]
		m.mu.Lock()
		m.servers[name] = &serverConn{name: name, cfg: cfg, status: Status{Status: "connecting"}}
		m.mu.Unlock()
		m.notify(onUpdate)
		go m.connect(name, cfg, onUpdate)
	}
	m.notify(onUpdate)
}

func (m *Manager) notify(onUpdate func()) {
	if onUpdate != nil {
		go onUpdate()
	}
}

// connect dials one server and refreshes its tool list.
func (m *Manager) connect(name string, cfg config.MCPServerCfg, onUpdate func()) {
	var tr transport
	var err error
	if cfg.Type == "remote" {
		tr = newHTTPTransport(cfg)
	} else {
		tr, err = startStdio(context.Background(), cfg, m.dir)
	}
	if err == nil {
		var cl *client
		cl, err = connect(context.Background(), tr)
		if err == nil {
			m.mu.Lock()
			m.servers[name] = &serverConn{name: name, cfg: cfg, status: Status{Status: "connected"}, tools: cl.tools, cl: cl}
			m.mu.Unlock()
			m.notify(onUpdate)
			return
		}
		_ = tr.close()
	}
	m.mu.Lock()
	m.servers[name] = &serverConn{name: name, cfg: cfg, status: Status{Status: "failed", Error: err.Error()}}
	m.mu.Unlock()
	m.notify(onUpdate)
}

// Info returns the current state of every server (for GET /mcp).
func (m *Manager) Info() []ServerInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]ServerInfo, 0, len(m.servers))
	for name, sc := range m.servers {
		tools := append([]Tool(nil), sc.tools...)
		out = append(out, ServerInfo{
			Name:   name,
			Type:   sc.cfg.Type,
			Status: sc.status,
			Tools:  tools,
		})
	}
	return out
}

// ToolNames lists every tool currently available, qualified as
// "<server>_<tool>" (opencode's naming for namespaced MCP tools).
func (m *Manager) ToolNames() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for name, sc := range m.servers {
		if sc.status.Status != "connected" {
			continue
		}
		for _, t := range sc.tools {
			out = append(out, name+"_"+t.Name)
		}
	}
	return out
}

// Client returns the live client for a server, if connected.
func (m *Manager) Client(server string) (*client, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sc, ok := m.servers[server]
	if !ok || sc.status.Status != "connected" || sc.cl == nil {
		return nil, false
	}
	return sc.cl, true
}

// Reconnect drops and re-establishes one server (used by POST /mcp/{name}/reconnect).
func (m *Manager) Reconnect(name string, onUpdate func()) bool {
	m.mu.Lock()
	sc, ok := m.servers[name]
	var cfg config.MCPServerCfg
	if ok {
		cfg = sc.cfg
		if sc.cl != nil {
			go sc.cl.close()
		}
		delete(m.servers, name)
	}
	m.mu.Unlock()
	if !ok || !cfg.On() {
		return false
	}
	m.connect(name, cfg, onUpdate)
	return true
}

// Close shuts every connection down (instance disposal).
func (m *Manager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, sc := range m.servers {
		if sc.cl != nil {
			go sc.cl.close()
		}
	}
	m.servers = map[string]*serverConn{}
}
