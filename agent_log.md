## 2026-12-19 13:25
- Forked vukappa4/WhatsApp-MCP to renatomoscati-creator/WhatsApp-MCP, checked out here (upstream remote = Walter).
- Built with CGO_ENABLED=0, go test ./... all pass; installed prod daemon (LaunchAgent io.github.vukappa4.whatsapp-mcp.prod).
- Added scripts/register-ton-mcp.sh: registers mcpServers.whatsapp in ~/.claude.json for ton userMcp, token never printed.

## 2026-12-19 13:55
- ton-harness PR #42 (feat/whatsapp-mcp): commandHooks run Walter gate, ask rules on send/group/history, ton:whatsapp skill; opus gate approved round 2, 191/191 tests.
- Added scripts/ship-ton-whatsapp.sh: merges PR #42 + fork PR #1, ff main harness checkout, verifies doctor + profile load.
- Pending: user runs ship link; pairing needs phone number (pair --phone).
## 2026-12-20 16:41
- Paired daemon via pair --phone, restarted with install: Paired yes, connected; initial sync 765 messages, 819 chats, 10093 persons.

## 2026-12-20 17:40
- feat/readonly-pacing: read-only mode (config.json read_only, CLI read-only on|off|status) and anti-ban pacing (typing 1-5 s, gap 2-5 s, caps 8/min 60/h 10 new chats/day, pacing.json). Opus gate round 1 fix-then-approve, fixes in cb5b394.
- Headless ton E2E on live setup: read path OK (ToolSearch select of 2 tools), unapproved send denied by ask rule.

## 2026-12-20 18:30
- Shipped read-only + pacing (fork #2 037e753) and skill rule (harness #43 ec3837c) via ship-readonly-pacing.sh: built/tested PR head before merge, reinstalled daemon (backup whatsapp-mcp.prev), paired/connected/read-write.
- Headless ton E2E: read path OK; read-only on hides send tools (0 exposed), model refused and left mode on; restored read-write.
- Open: one interactive approved send by user (exercises typing presence live).

## 2026-12-20 22:19
- CLAUDE.md: setup-claude rule no longer names missing `~/.claude-work`; now says every Claude config folder in use. ton doctor clean.

## 2026-12-20 22:40
- Live approved send verified: interactive ton session sent text to p_594 at 22:18:27 via ask dialog (denied=false), pacing.json recorded 1 action, call took ~2 s (typing + send). No self "ton test" message in store.
