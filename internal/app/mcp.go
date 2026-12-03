package app

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Intellexie/intellexor/internal/mcp"
	"github.com/Intellexie/intellexor/internal/tool"
)

// mcpTool adapts one MCP server tool to the tool.Tool interface so the
// prompt loop can offer and run it like any built-in. Tools are qualified as
// "<server>_<tool>" (opencode's namespaced naming).
type mcpTool struct {
	Mgr       *mcp.Manager
	Server    string
	Tool      string
	Qualified string
	Def       mcp.Tool
}

func (t *mcpTool) Name() string { return t.Qualified }

func (t *mcpTool) Description() string { return t.Def.Description }

// Schema returns the server's inputSchema; a missing or malformed one
// degrades to an open object schema so the call still goes through.
func (t *mcpTool) Schema() map[string]any {
	schema := map[string]any{"type": "object"}
	if len(t.Def.InputSchema) > 0 {
		var m map[string]any
		if json.Unmarshal(t.Def.InputSchema, &m) == nil && m != nil {
			return m
		}
	}
	return schema
}

func (t *mcpTool) Run(c *tool.Ctx, args json.RawMessage) (tool.Result, error) {
	cl, ok := t.Mgr.Client(t.Server)
	if !ok {
		return tool.Result{}, fmt.Errorf("MCP server %q is not connected", t.Server)
	}
	text, isErr, err := cl.CallTool(c.Ctx, t.Tool, args)
	if err != nil {
		return tool.Result{}, err
	}
	if isErr {
		return tool.Result{Output: text}, fmt.Errorf("%s", text)
	}
	return tool.Result{
		Title:    t.Qualified,
		Output:   text,
		Metadata: map[string]any{"server": t.Server, "tool": t.Tool},
	}, nil
}

// mcpDynamic returns a resolver for the registry that serves the MCP tools
// currently connected for the instance.
func mcpDynamic(i *Instance) func(string) (tool.Tool, bool) {
	return func(qualified string) (tool.Tool, bool) {
		if i.MCP == nil {
			return nil, false
		}
		for _, info := range i.MCP.Info() {
			if info.Status.Status != "connected" {
				continue
			}
			if !strings.HasPrefix(qualified, info.Name+"_") {
				continue
			}
			raw := qualified[len(info.Name)+1:]
			for _, t := range info.Tools {
				if t.Name == raw {
					return &mcpTool{
						Mgr:       i.MCP,
						Server:    info.Name,
						Tool:      raw,
						Qualified: qualified,
						Def:       t,
					}, true
				}
			}
		}
		return nil, false
	}
}
