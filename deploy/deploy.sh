#!/bin/bash
# Installs the gateway from this checkout: builds it-router and autoguard (the dontAsk hook) and installs them, with run.sh, into the gateway directory
# (default ~/.config/it-gateway, override with IT_GATEWAY_DIR; created if missing). Whatever it replaces is first copied to
# <dir>/backup-<timestamp>/. It does not restart anything: restarting is a separate, deliberate step (see the README).
#   deploy.sh --dry-run   show what would change, touch nothing
set -euo pipefail
REPO=$(cd "$(dirname "$0")/.." && pwd)
DEST=${IT_GATEWAY_DIR:-$HOME/.config/it-gateway}
DRY=0; [ "${1:-}" = --dry-run ] && DRY=1
TS=$(date +%Y%m%d-%H%M%S)
TMP=$(mktemp -d); trap 'rm -rf "$TMP"' EXIT

echo "repo: $REPO"; echo "dest: $DEST"
( cd "$REPO" && test -z "$(gofmt -l .)" && go vet ./... && go build -o "$TMP/it-router" . && go build -o "$TMP/autoguard" ./autoguard )
cp "$REPO/deploy/run.sh" "$TMP/run.sh"
[ -d "$DEST" ] || echo "dest does not exist yet: it is created"

plan() { # <name> <mode>
  local f=$1
  if [ ! -e "$DEST/$f" ]; then echo "  new      $f"; elif cmp -s "$TMP/$f" "$DEST/$f"; then echo "  same     $f"; else echo "  replace  $f"; fi
}
echo "changes:"; plan it-router; plan autoguard; plan run.sh
api=${MIMIR_API:-$(sed -n 's/^MIMIR_API=\([a-z]*\).*/\1/p' "$DEST/env" 2>/dev/null | tail -1)}
if [ "${api:-anthropic}" = openai ]; then
  found=
  for var in MIMIR_V1_URL MIMIR_OPENAI_URL; do # old name still accepted
    if [ -n "${!var:-}" ] || grep -qs "^$var=." "$DEST/env"; then found=1; break; fi
  done
  if [ -z "$found" ]; then
    echo "WARNING: MIMIR_V1_URL (needed by MIMIR_API=openai) is set neither in $DEST/env nor here: the gateway will exit at start-up (see .env.example)"
  fi
else
  var=MIMIR_ANTHROPIC_URL
  if [ -z "${!var:-}" ] && ! grep -qs "^$var=." "$DEST/env"; then
    echo "WARNING: $var (needed by MIMIR_API=${api:-anthropic}) is set neither in $DEST/env nor here: the gateway will exit at start-up (see .env.example)"
  fi
fi
[ $DRY = 1 ] && { echo "dry run: nothing changed"; exit 0; }

mkdir -p "$DEST"; BK=$DEST/backup-$TS
for f in it-router autoguard run.sh; do
  if [ -e "$DEST/$f" ]; then mkdir -p "$BK"; cp -p "$DEST/$f" "$BK/$f"; fi
  cp "$TMP/$f" "$DEST/$f.new.$$" && chmod +x "$DEST/$f.new.$$" && mv "$DEST/$f.new.$$" "$DEST/$f" # atomic replace
done
if [ -d "$BK" ]; then echo "installed. Backup of what was replaced: $BK"; else echo "installed (nothing to back up)"; fi
echo "Restart is separate: launchctl bootout gui/$(id -u)/io.cubbit.it-router, wait until 'launchctl print gui/$(id -u)/io.cubbit.it-router' fails, then launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/io.cubbit.it-router.plist"
