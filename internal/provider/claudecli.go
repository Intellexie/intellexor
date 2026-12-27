package provider

import (
	"os/exec"
	"strings"
)

// The "claude-cli" protocol runs Anthropic Claude through the local `claude`
// CLI (Claude Code) instead of an HTTP API: each turn spawns
//
//	claude -p --output-format stream-json --verbose --include-partial-messages
//
// in the project directory with the prompt on stdin, and the CLI owns the
// credentials (the user logs in with `claude auth login`) and the conversation
// history (we pass --resume with the session id the CLI reported). See
// internal/app/claude.go for the runner.

// ClaudeCLIProviderID is the provider id of the built-in claude CLI provider.
const ClaudeCLIProviderID = "claude-cli"

// ClaudeCLIModelID is the placeholder model of the built-in provider. Any
// other model id configured under provider.claude-cli.models is passed to the
// CLI as --model.
const ClaudeCLIModelID = "claude-code"

// claudeOnPath reports whether the default `claude` binary resolves.
func claudeOnPath() bool {
	_, err := exec.LookPath("claude")
	return err == nil
}

// ClaudeCLICommand resolves the claude binary to invoke for a directory:
// provider.claude-cli.options.command when configured, else "claude" from
// PATH. Shared by the turn runner and the test-connection endpoint.
func ClaudeCLICommand(dir string) string {
	all, _ := List(dir)
	if r, ok := all[ClaudeCLIProviderID]; ok && r.Command != "" {
		return r.Command
	}
	return "claude"
}

// registerClaudeCLI adds the built-in claude CLI provider when it is usable:
// the binary resolves on PATH, or config declares the provider explicitly
// (with a custom command). It is a no-op when the provider was already added
// from config.
func registerClaudeCLI(connected map[string]*Resolved, order *[]string, disabled map[string]bool) {
	if disabled[ClaudeCLIProviderID] {
		return
	}
	if _, ok := connected[ClaudeCLIProviderID]; ok {
		return
	}
	if !claudeOnPath() {
		return
	}
	connected[ClaudeCLIProviderID] = &Resolved{
		ID:       ClaudeCLIProviderID,
		Name:     "Anthropic Claude (CLI)",
		Protocol: "claude-cli",
		Source:   "cli",
		Models: map[string]Model{
			ClaudeCLIModelID: {ID: ClaudeCLIModelID, Name: "Claude Code", ToolCall: true},
		},
	}
	*order = append(*order, ClaudeCLIProviderID)
}

// claudeCLIModelName is the display name for a configured claude-cli model.
func claudeCLIModelName(id string) string {
	if id == ClaudeCLIModelID || strings.TrimSpace(id) == "" {
		return "Claude Code"
	}
	return id
}
