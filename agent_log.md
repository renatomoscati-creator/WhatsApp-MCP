## 2026-12-19 13:25
- Forked vukappa4/WhatsApp-MCP to renatomoscati-creator/WhatsApp-MCP, checked out here (upstream remote = Walter).
- Built with CGO_ENABLED=0, go test ./... all pass; installed prod daemon (LaunchAgent io.github.vukappa4.whatsapp-mcp.prod).
- Added scripts/register-ton-mcp.sh: registers mcpServers.whatsapp in ~/.claude.json for ton userMcp, token never printed.

## 2026-12-19 13:55
- ton-harness PR #42 (feat/whatsapp-mcp): commandHooks run Walter gate, ask rules on send/group/history, ton:whatsapp skill; opus gate approved round 2, 191/191 tests.
- Added scripts/ship-ton-whatsapp.sh: merges PR #42 + fork PR #1, ff main harness checkout, verifies doctor + profile load.
- Pending: user runs ship link; pairing needs phone number (pair --phone).
