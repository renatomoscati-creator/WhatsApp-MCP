#!/usr/bin/env bash
# Registers the local WhatsApp MCP daemon in ~/.claude.json (mcpServers.whatsapp) so ton's
# `userMcp: ["whatsapp"]` can load it. The bearer token is read from the daemon's token file
# and never printed or passed on argv. Then checks the endpoint answers with that token.
# Rollback: restore the backup printed below, or delete mcpServers.whatsapp from ~/.claude.json.
set -euo pipefail

DATA="$HOME/Library/Application Support/WhatsAppMCP/prod"
TOKEN_FILE="$DATA/token"
URL="http://127.0.0.1:8765/mcp"
CFG="$HOME/.claude.json"

[ -s "$TOKEN_FILE" ] || { echo "no token at $TOKEN_FILE: run whatsapp-mcp install first" >&2; exit 1; }
[ -f "$CFG" ] || { echo "no $CFG" >&2; exit 1; }

BACKUP="$CFG.bak-whatsapp-$(date +%Y%m%d%H%M%S)"
cp -p "$CFG" "$BACKUP"
echo "backup: $BACKUP"

python3 -I - "$CFG" "$TOKEN_FILE" "$URL" <<'PY'
import json, os, sys, tempfile
cfg, token_file, url = sys.argv[1:4]
token = open(token_file).read().strip()
with open(cfg) as f:
    data = json.load(f)
data.setdefault("mcpServers", {})["whatsapp"] = {
    "type": "http", "url": url, "headers": {"Authorization": "Bearer " + token},
}
fd, tmp = tempfile.mkstemp(dir=os.path.dirname(cfg), prefix=".claude.json.")
with os.fdopen(fd, "w") as f:
    json.dump(data, f, indent=2)
os.chmod(tmp, os.stat(cfg).st_mode & 0o777)
os.replace(tmp, cfg)
print("registered mcpServers.whatsapp ->", url)
PY

# Self-check: entry present, endpoint answers MCP initialize with the token (header via a 0600 temp file).
jq -e '.mcpServers.whatsapp.url == "'"$URL"'"' "$CFG" >/dev/null
HDR="$(mktemp)"; chmod 600 "$HDR"; trap 'rm -f "$HDR"' EXIT
printf 'Authorization: Bearer %s\n' "$(cat "$TOKEN_FILE")" > "$HDR"
CODE="$(curl -s -o /dev/null -w '%{http_code}' -H @"$HDR" -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' -X POST "$URL" \
  -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"ton-check","version":"0"}}}')"
[ "$CODE" = "200" ] || { echo "endpoint check failed: HTTP $CODE" >&2; exit 1; }
echo "endpoint OK (HTTP 200)"
