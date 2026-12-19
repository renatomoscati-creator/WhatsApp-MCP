#!/usr/bin/env bash
# Ships the WhatsApp MCP into the live ton harness: merges ton-harness PR #42 and WhatsApp-MCP PR #1 on GitHub,
# fast-forwards the harness main checkout (the live `ton`), then verifies.
# Rollback: gh pr revert 42 --repo renatomoscati-creator/ton-harness, then git -C ~/ton-harness pull --ff-only.
set -euo pipefail

HARNESS=/Users/renatomoscati/ton-harness
H_REPO=renatomoscati-creator/ton-harness
F_REPO=renatomoscati-creator/WhatsApp-MCP
EXE="$HOME/Library/Application Support/WhatsAppMCP/bin/whatsapp-mcp"

echo "== preflight"
# ton refuses to launch if userMcp "whatsapp" is missing from ~/.claude.json
jq -e '.mcpServers.whatsapp.url' "$HOME/.claude.json" >/dev/null || { echo "mcpServers.whatsapp missing: run scripts/register-ton-mcp.sh" >&2; exit 1; }
[ -x "$EXE" ] || { echo "daemon binary missing at $EXE" >&2; exit 1; }
# capture first: `status | grep -q` under pipefail fails on SIGPIPE when grep exits early
STATUS="$("$EXE" status 2>&1)"
grep -q 'running=yes' <<<"$STATUS" || { echo "daemon not running" >&2; exit 1; }
[ "$(git -C "$HARNESS" branch --show-current)" = main ] || { echo "harness main checkout is not on main: not touching it" >&2; exit 1; }
[ -z "$(git -C "$HARNESS" status --porcelain --untracked-files=no)" ] || { echo "harness main checkout has uncommitted changes: not touching it" >&2; exit 1; }
[ "$(gh pr view 42 --repo "$H_REPO" --json mergeable --jq .mergeable)" = MERGEABLE ] || { echo "PR #42 not mergeable" >&2; exit 1; }

echo "== merge"
gh pr merge 42 --repo "$H_REPO" --squash
gh pr merge 1 --repo "$F_REPO" --squash

echo "== update live harness"
git -C "$HARNESS" pull --ff-only -q origin main

echo "== verify"
[ "$(gh pr view 42 --repo "$H_REPO" --json state --jq .state)" = MERGED ]
grep -q '"ton:whatsapp"' "$HARNESS/profiles/default.json"
[ -f "$HARNESS/skills/whatsapp/SKILL.md" ]
(cd "$HARNESS" && node bin/ton doctor >/dev/null) || { echo "ton doctor failed after merge: see rollback at top of script" >&2; exit 1; }
(cd "$HARNESS" && node --input-type=module -e 'import { loadProfile, userMcpServers } from "./src/profile.ts"; const p = loadProfile("default"); const s = userMcpServers(p.userMcp); if (!s.whatsapp || !p.commandHooks?.PreToolUse.length) process.exit(1); console.log("profile loads, whatsapp server + gate present");')
echo "OK: live. New ton sessions get ton:whatsapp and the deferred mcp__whatsapp__* tools."
