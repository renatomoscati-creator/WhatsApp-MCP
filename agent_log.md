## 2026-12-19 13:25
- Forked vukappa4/WhatsApp-MCP to renatomoscati-creator/WhatsApp-MCP, checked out here (upstream remote = Walter).
- Built with CGO_ENABLED=0, go test ./... all pass; installed prod daemon (LaunchAgent io.github.vukappa4.whatsapp-mcp.prod).
- Added scripts/register-ton-mcp.sh: registers mcpServers.whatsapp in ~/.claude.json for ton userMcp, token never printed.
