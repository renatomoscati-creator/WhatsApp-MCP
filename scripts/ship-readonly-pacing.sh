#!/usr/bin/env bash
# Ships read-only mode + anti-ban pacing: merges the fork PR and the harness skill PR, rebuilds the daemon from the
# fork's main, reinstalls it (keeps a backup of the running binary), fast-forwards the live harness, then verifies.
# Usage: ship-readonly-pacing.sh <fork-pr-number> <harness-pr-number>
# Rollback: "$HOME/Library/Application Support/WhatsAppMCP/whatsapp-mcp.prev" install   (restores the old daemon)
#           gh pr revert <n> on each repo for the code.
set -euo pipefail

FORK_PR="${1:?fork PR number}"; HARNESS_PR="${2:?harness PR number}"
WZPP=/Users/renatomoscati/wzpp
HARNESS=/Users/renatomoscati/ton-harness
F_REPO=renatomoscati-creator/WhatsApp-MCP
H_REPO=renatomoscati-creator/ton-harness
APP="$HOME/Library/Application Support/WhatsAppMCP"
EXE="$APP/bin/whatsapp-mcp"
BUILD="$(mktemp -d)"; trap 'rm -rf "$BUILD"' EXIT

clean_main() { [ "$(git -C "$1" branch --show-current)" = main ] && [ -z "$(git -C "$1" status --porcelain --untracked-files=no)" ]; }

echo "== preflight"
clean_main "$WZPP" || { echo "$WZPP is not a clean main checkout" >&2; exit 1; }
clean_main "$HARNESS" || { echo "$HARNESS is not a clean main checkout" >&2; exit 1; }
for pr in "$F_REPO:$FORK_PR" "$H_REPO:$HARNESS_PR"; do
  [ "$(gh pr view "${pr#*:}" --repo "${pr%%:*}" --json mergeable --jq .mergeable)" = MERGEABLE ] || { echo "PR $pr not mergeable" >&2; exit 1; }
done
STATUS="$("$EXE" status 2>&1)"
grep -q 'Paired:   yes' <<<"$STATUS" || { echo "daemon not paired: fix before shipping" >&2; exit 1; }

echo "== merge"
gh pr merge "$FORK_PR" --repo "$F_REPO" --squash
gh pr merge "$HARNESS_PR" --repo "$H_REPO" --squash
git -C "$WZPP" pull --ff-only -q origin main
git -C "$HARNESS" pull --ff-only -q origin main

echo "== build and test daemon from fork main"
(cd "$WZPP" && CGO_ENABLED=0 go build -o "$BUILD/whatsapp-mcp" ./cmd/whatsapp-mcp && go test ./... >/dev/null)

echo "== reinstall daemon (backup: $APP/whatsapp-mcp.prev)"
cp -p "$EXE" "$APP/whatsapp-mcp.prev"
"$BUILD/whatsapp-mcp" install

echo "== verify"
for _ in $(seq 1 30); do STATUS="$("$EXE" status 2>&1)"; grep -q 'connected' <<<"$STATUS" && break; sleep 2; done
grep -q 'running=yes' <<<"$STATUS" || { echo "daemon not running after install: roll back" >&2; exit 1; }
grep -q 'Paired:   yes' <<<"$STATUS" || { echo "daemon lost pairing: roll back" >&2; exit 1; }
grep -q 'Mode:.*read-write' <<<"$STATUS" || { echo "expected read-write mode by default" >&2; exit 1; }
"$EXE" read-only status
grep -q 'read-only mode or a pacing cap' "$HARNESS/skills/whatsapp/SKILL.md"
(cd "$HARNESS" && node bin/ton doctor >/dev/null) || { echo "ton doctor failed" >&2; exit 1; }
echo "OK: daemon rebuilt with read-only mode + pacing, paired, read-write; harness skill updated."
