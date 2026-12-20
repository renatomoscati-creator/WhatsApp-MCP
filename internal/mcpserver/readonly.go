package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/vukappa4/whatsapp-mcp/internal/config"
	"github.com/vukappa4/whatsapp-mcp/internal/hooks"
)

// readOnly reports whether config.json says read_only. It reads the file on
// every call, so a change applies to the next request, no restart and no
// wait. It fails closed: when the file cannot be read, the last known value
// holds, and before any successful read the daemon is read-only. A file whose
// other keys are wrong still gives its read_only.
func (s *Server) readOnly() bool {
	st, err := config.LoadSettings(s.DataDir)
	if err != nil {
		var lenient struct {
			ReadOnly *bool `json:"read_only"`
		}
		if b, rerr := os.ReadFile(config.SettingsFile(s.DataDir)); rerr == nil && json.Unmarshal(bytes.TrimPrefix(b, []byte("\xEF\xBB\xBF")), &lenient) == nil {
			st, err = config.Settings{ReadOnly: lenient.ReadOnly}, nil
		}
	}
	s.roMu.Lock()
	defer s.roMu.Unlock()
	if err != nil {
		if !s.roKnown {
			return true
		}
		s.logger().Warn("read config.json for read_only: keeping the last value", "read_only", s.roLast, "err", err)
		return s.roLast
	}
	s.roKnown, s.roLast = true, st.ReadOnlyOn()
	return s.roLast
}

func (s *Server) readOnlyMessage() string {
	return "read-only mode is on: nothing is sent. Set read_only to false in " + config.SettingsFile(s.DataDir) + " to allow sending."
}

// readOnlyGuard hides the tools that act from tools/list and refuses a call
// of one while read_only is on. It is server-side: it does not depend on the
// client or on the Claude Code hooks.
func (s *Server) readOnlyGuard(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		switch method {
		case "tools/call":
			if c, ok := req.(*mcp.CallToolRequest); ok && c.Params != nil && !slices.Contains(hooks.ReadTools, c.Params.Name) && s.readOnly() {
				return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: s.readOnlyMessage()}}}, nil
			}
		case "tools/list":
			res, err := next(ctx, method, req)
			if l, ok := res.(*mcp.ListToolsResult); ok && err == nil && l != nil && s.readOnly() {
				out := *l
				out.Tools = slices.DeleteFunc(slices.Clone(l.Tools), func(t *mcp.Tool) bool { return !slices.Contains(hooks.ReadTools, t.Name) })
				return &out, nil
			}
			return res, err
		}
		return next(ctx, method, req)
	}
}

// modeLine is the "Mode:" line of whatsapp_status.
func (s *Server) modeLine() string {
	if s.readOnly() {
		return "Mode: read-only (" + config.SettingsFile(s.DataDir) + " has read_only true: nothing is sent)"
	}
	return "Mode: read-write"
}
