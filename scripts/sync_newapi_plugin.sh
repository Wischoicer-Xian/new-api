#!/usr/bin/env bash
# Install an external task plugin through new-api's native upload API.
# Credentials come from the environment; never from the repository.
set -euo pipefail

base_url="${NEWAPI_BASE_URL:-http://127.0.0.1:3000}"
admin_token="${NEWAPI_ADMIN_TOKEN:-}"
plugin=""
dry_run=0
for arg in "$@"; do
  case "$arg" in
    --dry-run) dry_run=1 ;;
    --help|-h) echo "usage: $0 [--dry-run] [plugin.js]" >&2; exit 0 ;;
    *) if [ -z "$plugin" ]; then plugin="$arg"; else echo "unexpected argument: $arg" >&2; exit 1; fi ;;
  esac
done
if [ -z "$plugin" ]; then
  plugin="wis-plugins/apinebula-connect/plugin.js"
fi

if [ ! -f "$plugin" ]; then
  echo "plugin source not found: $plugin" >&2
  exit 1
fi
if ! command -v sha256sum >/dev/null 2>&1 && ! command -v shasum >/dev/null 2>&1; then
  echo "sha256sum or shasum is required" >&2
  exit 1
fi
digest() {
  if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1" | cut -d' ' -f1; else shasum -a 256 "$1" | cut -d' ' -f1; fi
}
sha="$(digest "$plugin")"
echo "plugin: $plugin"
echo "sha256: $sha"
if [ "$dry_run" -eq 1 ]; then
  echo "dry-run: no request sent"
  exit 0
fi
if [ -z "$admin_token" ]; then
  echo "NEWAPI_ADMIN_TOKEN is required" >&2
  exit 1
fi

payload="$(python3 - "$plugin" "$sha" <<'PY'
import json, sys
source = open(sys.argv[1], encoding="utf-8").read()
print(json.dumps({"source": source, "sourceSha256": sys.argv[2], "enabled": True}))
PY
)"
tmp="$(mktemp)"
trap 'rm -f "$tmp"' EXIT
status="$(curl --silent --show-error --fail-with-body \
  --request POST "${base_url%/}/api/plugin/task" \
  --header "Authorization: Bearer $admin_token" \
  --header "Content-Type: application/json" \
  --data-binary "$payload" \
  --output "$tmp" --write-out '%{http_code}')" || {
    echo "upload failed (http ${status:-0}): $(cat "$tmp")" >&2
    exit 1
  }
python3 - "$tmp" "$sha" <<'PY'
import json, sys
reply = json.load(open(sys.argv[1], encoding="utf-8"))
if not reply.get("success"):
    raise SystemExit("upload rejected: " + json.dumps(reply, ensure_ascii=False))
data = reply.get("data") or {}
plugin_row = data.get("plugin") or {}
got = str(plugin_row.get("source_hash", "")).lower()
if got and got != sys.argv[2].lower():
    raise SystemExit("installed source sha256 mismatch: " + got)
meta = data.get("meta") or {}
print("installed: %s@%s (sha256 %s)" % (meta.get("key", "?"), meta.get("version", "?"), got))
PY
