#!/usr/bin/env bash
# Ships read-only mode + anti-ban pacing. Order: build and test the exact PR head first; only then merge the fork PR
# and the harness skill PR, check main's tree equals the tested head, install that tested binary (backup kept),
# fast-forward both main checkouts, and verify the daemon is paired, read-write and freshly connected.
# Usage: ship-readonly-pacing.sh <fork-pr> <harness-pr>    Env: TON_HARNESS (default ~/ton-harness)
# Rollback: "$HOME/Library/Application Support/WhatsAppMCP/whatsapp-mcp.prev" install, then gh pr revert on each PR.
set -euo pipefail

FORK_PR="${1:-2}"; HARNESS_PR="${2:-43}"   # defaults: WhatsApp-MCP #2, ton-harness #43
SRC="$(cd "$(dirname "$0")/.." && pwd)"                                      # checkout holding this script (PR head)
WZPP="$(git -C "$SRC" worktree list --porcelain | awk '/^worktree /{print $2; exit}')"  # main checkout of the fork
HARNESS="${TON_HARNESS:-$HOME/ton-harness}"
F_REPO=renatomoscati-creator/WhatsApp-MCP
H_REPO=renatomoscati-creator/ton-harness
APP="$HOME/Library/Application Support/WhatsAppMCP"
EXE="$APP/bin/whatsapp-mcp"
BUILD="$(mktemp -d)"; trap 'rm -rf "$BUILD"' EXIT
die() { echo "FAIL: $*" >&2; exit 1; }
clean_main() { [ "$(git -C "$1" branch --show-current)" = main ] && [ -z "$(git -C "$1" status --porcelain --untracked-files=no)" ]; }

echo "== preflight"
clean_main "$WZPP" || die "$WZPP is not a clean main checkout"
clean_main "$HARNESS" || die "$HARNESS is not a clean main checkout"
HEAD_SHA="$(git -C "$SRC" rev-parse HEAD)"
[ "$(gh pr view "$FORK_PR" --repo "$F_REPO" --json headRefOid --jq .headRefOid)" = "$HEAD_SHA" ] || die "fork PR head is not $SRC HEAD"
# GitHub reports UNKNOWN for a while after a push: wait it out, fail only on a real answer
for pr in "$F_REPO:$FORK_PR" "$H_REPO:$HARNESS_PR"; do
  for _ in $(seq 1 15); do
    M="$(gh pr view "${pr#*:}" --repo "${pr%%:*}" --json mergeable --jq .mergeable)"; [ "$M" = UNKNOWN ] || break; sleep 2
  done
  [ "$M" = MERGEABLE ] || die "PR $pr is $M, not MERGEABLE"
done
grep -q 'Paired:   yes' <<<"$("$EXE" status 2>&1)" || die "daemon not paired"

echo "== build and test PR head $HEAD_SHA (nothing merged yet)"
(cd "$SRC" && CGO_ENABLED=0 go build -o "$BUILD/whatsapp-mcp" ./cmd/whatsapp-mcp && go vet ./... && go test ./... >/dev/null) || die "build/test failed: nothing merged"

echo "== merge"
gh pr merge "$FORK_PR" --repo "$F_REPO" --squash
gh pr merge "$HARNESS_PR" --repo "$H_REPO" --squash
git -C "$WZPP" pull --ff-only -q origin main
git -C "$HARNESS" pull --ff-only -q origin main
[ "$(git -C "$WZPP" rev-parse 'HEAD^{tree}')" = "$(git -C "$SRC" rev-parse 'HEAD^{tree}')" ] || die "merged main differs from tested head: not installing"

echo "== reinstall daemon (backup: $APP/whatsapp-mcp.prev)"
cp -p "$EXE" "$APP/whatsapp-mcp.prev"
SINCE="$(date +%Y-%m-%dT%H:%M:%S)"
"$BUILD/whatsapp-mcp" install

echo "== verify"
# events are listed newest first: a "connected" newer than the install, with no disconnect/logout logged after it
fresh_connected() { "$EXE" status 2>&1 | sed -n '/Recent connection events/,$p' | awk -v s="$SINCE" '
  substr($1,1,19) < s { exit }
  $2 ~ /disconnect|logged_out|stream_replaced|not_paired/ && !ok { bad=1 }
  $2=="connected" && !bad { ok=1 }
  END { exit !ok }'; }
for _ in $(seq 1 45); do fresh_connected && break; sleep 2; done
fresh_connected || die "no fresh 'connected' event within 90 s: roll back"
STATUS="$("$EXE" status 2>&1)"
grep -q 'running=yes' <<<"$STATUS" || die "daemon not running"
grep -q 'Paired:   yes' <<<"$STATUS" || die "daemon lost pairing"
grep -q 'Mode:.*read-write' <<<"$STATUS" || die "expected read-write by default"
grep -q 'read-only mode or a pacing cap' "$HARNESS/skills/whatsapp/SKILL.md" || die "harness skill not updated"
(cd "$HARNESS" && node bin/ton doctor >/dev/null) || die "ton doctor failed"
echo "OK: daemon $HEAD_SHA installed, paired, connected, read-write; harness skill updated."
