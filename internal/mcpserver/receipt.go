package mcpserver

import (
	"context"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/vukappa4/whatsapp-mcp/internal/hooks"
)

// requireReceipt is the innermost middleware: a call of a tool that needs
// a gate receipt (hooks.NeedsReceipt) runs only by consuming the one the
// PreToolUse gate left for this very call: same tool_use_id, which Claude
// Code sends in _meta, same tool, same arguments. Without one the gate did not
// check the call, because the Claude config folder it comes from runs an
// older gate or none: the call fails closed.
func (s *Server) requireReceipt(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		c, ok := req.(*mcp.CallToolRequest)
		if method != "tools/call" || !ok || c.Params == nil || !hooks.NeedsReceipt(c.Params.Name) {
			return next(ctx, method, req)
		}
		id, _ := c.Params.Meta[hooks.ToolUseIDMeta].(string)
		found, err := hooks.ConsumeReceipt(s.DataDir, id, c.Params.Name, c.Params.Arguments, s.now())
		if err != nil {
			s.logger().Warn("read the gate receipts", "tool", c.Params.Name, "err", err)
		}
		if !found {
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf(
				"%s refused: the WhatsApp send gate did not check this call. Tell the user to run `whatsapp-mcp update` and "+
					"`whatsapp-mcp setup-claude --profile %s` in this Claude config folder, then restart Claude Code.",
				c.Params.Name, s.Profile)}}}, nil
		}
		return next(ctx, method, req)
	}
}
