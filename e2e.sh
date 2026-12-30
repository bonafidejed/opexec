#!/usr/bin/env bash
#
# e2e.sh - end-to-end validation runner for opexec.
#   ./e2e.sh -connect           -> exercise the 1Password Connect path
#   ./e2e.sh -serviceaccount    -> exercise the Service Account token path
#   ./e2e.sh -connect-fallback  -> force a dead Connect host and verify the run
#                                  transparently falls back to the Service Account
#
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$SCRIPT_DIR"

ENV_FILE=".env"
PAYLOAD="payloads/payload.json"
BIN="opexec"
# Default unreachable Connect host (port 1: nothing listening -> instant refused).
# Override with E2E_BAD_CONNECT_HOST to simulate other failures.
BAD_CONNECT_HOST="${E2E_BAD_CONNECT_HOST:-http://127.0.0.1:1}"

usage() {
  cat >&2 <<'EOF'
Error: exactly one mode option is required.

Usage: ./e2e.sh (-connect | -serviceaccount | -connect-fallback)

  -connect           Validate the 1Password Connect path
                     (needs OP_CONNECT_HOST and OP_CONNECT_TOKEN in .env)
  -serviceaccount    Validate the Service Account path
                     (needs OP_SERVICE_ACCOUNT_TOKEN in .env)
  -connect-fallback  Validate the Connect->Service-Account fallback path.
                     Forces a dead Connect host (E2E_BAD_CONNECT_HOST, default
                     http://127.0.0.1:1) and asserts the Service Account serves.
                     (needs OP_SERVICE_ACCOUNT_TOKEN in .env)

Examples:
  ./e2e.sh -connect
  ./e2e.sh -serviceaccount
  ./e2e.sh -connect-fallback
EOF
}

# --- require exactly one valid mode ---
if [ "$#" -ne 1 ]; then
  echo "Error: expected exactly one option, got $#." >&2
  usage; exit 2
fi
case "$1" in
  -connect)           MODE="connect" ;;
  -serviceaccount)    MODE="serviceaccount" ;;
  -connect-fallback)  MODE="connect-fallback" ;;
  *) echo "Error: unknown option '$1'." >&2; usage; exit 2 ;;
esac

# --- preflight ---
[ -f "$ENV_FILE" ] || { echo "Error: $ENV_FILE not found in $SCRIPT_DIR" >&2; exit 1; }
[ -f "$PAYLOAD" ]  || { echo "Error: $PAYLOAD not found" >&2; exit 1; }

# Parse KEY=value from .env (no 'source' -> no code-exec, nothing exported).
# Handles 'export ' prefix, spaces, surrounding quotes, CRLF, comments; last match wins.
get_env_var() {
  local key="$1" line trimmed k v result=""
  while IFS= read -r line || [ -n "$line" ]; do
    line=${line%$'\r'}
    trimmed="${line#"${line%%[![:space:]]*}"}"
    case "$trimmed" in ''|'#'*) continue ;; esac
    trimmed="${trimmed#export }"; trimmed="${trimmed#export	}"
    case "$trimmed" in *=*) ;; *) continue ;; esac
    k="${trimmed%%=*}"; v="${trimmed#*=}"
    k="${k#"${k%%[![:space:]]*}"}"; k="${k%"${k##*[![:space:]]}"}"
    [ "$k" = "$key" ] && result="$v"
  done < "$ENV_FILE"
  result="${result#"${result%%[![:space:]]*}"}"; result="${result%"${result##*[![:space:]]}"}"
  local l=${#result}
  if [ "$l" -ge 2 ]; then
    local f="${result:0:1}" e="${result: -1}"
    if { [ "$f" = '"' ] && [ "$e" = '"' ]; } || { [ "$f" = "'" ] && [ "$e" = "'" ]; }
    then result="${result:1:l-2}"; fi
  fi
  printf '%s' "$result"
}

# --- load only the needed vars for the chosen mode ---
case "$MODE" in
  connect)
    OP_CONNECT_HOST="$(get_env_var OP_CONNECT_HOST)"
    OP_CONNECT_TOKEN="$(get_env_var OP_CONNECT_TOKEN)"
    [ -n "$OP_CONNECT_HOST" ]  || { echo "Error: OP_CONNECT_HOST missing/empty in $ENV_FILE" >&2; exit 1; }
    [ -n "$OP_CONNECT_TOKEN" ] || { echo "Error: OP_CONNECT_TOKEN missing/empty in $ENV_FILE" >&2; exit 1; }
    ;;
  serviceaccount)
    OP_SERVICE_ACCOUNT_TOKEN="$(get_env_var OP_SERVICE_ACCOUNT_TOKEN)"
    [ -n "$OP_SERVICE_ACCOUNT_TOKEN" ] || { echo "Error: OP_SERVICE_ACCOUNT_TOKEN missing/empty in $ENV_FILE" >&2; exit 1; }
    ;;
  connect-fallback)
    # Needs a real Service Account token (that is what rescues the dead Connect host).
    OP_SERVICE_ACCOUNT_TOKEN="$(get_env_var OP_SERVICE_ACCOUNT_TOKEN)"
    [ -n "$OP_SERVICE_ACCOUNT_TOKEN" ] || { echo "Error: OP_SERVICE_ACCOUNT_TOKEN missing/empty in $ENV_FILE" >&2; exit 1; }
    ;;
esac

# --- build (always test current code) ---
echo "==> go build -o $BIN ."
go build -o "$BIN" .

# --- run, isolated env; payload to stdin; capture stdout AND stderr for assertions ---
echo "==> Running '$MODE' mode (stdout captured, stderr shown, logs also to opexec.log)"
TMP_OUT="$(mktemp)"; TMP_ERR="$(mktemp)"
trap 'rm -f "$TMP_OUT" "$TMP_ERR"' EXIT
set +e
if [ "$MODE" = "connect" ]; then
  env \
    -u OP_SERVICE_ACCOUNT_TOKEN \
    OP_CONNECT_HOST="$OP_CONNECT_HOST" \
    OP_CONNECT_TOKEN="$OP_CONNECT_TOKEN" \
    "./$BIN" -file < "$PAYLOAD" >"$TMP_OUT" 2>"$TMP_ERR"
  rc=$?
elif [ "$MODE" = "serviceaccount" ]; then
  env \
    -u OP_CONNECT_HOST -u OP_CONNECT_TOKEN \
    OP_SERVICE_ACCOUNT_TOKEN="$OP_SERVICE_ACCOUNT_TOKEN" \
    "./$BIN" -file < "$PAYLOAD" >"$TMP_OUT" 2>"$TMP_ERR"
  rc=$?
else
  # connect-fallback: all three present so the fallback is reachable, but the
  # Connect host is dead so the primary path MUST fail and fall back to SA.
  env \
    OP_CONNECT_HOST="$BAD_CONNECT_HOST" \
    OP_CONNECT_TOKEN="e2e-fallback-probe" \
    OP_SERVICE_ACCOUNT_TOKEN="$OP_SERVICE_ACCOUNT_TOKEN" \
    "./$BIN" -file < "$PAYLOAD" >"$TMP_OUT" 2>"$TMP_ERR"
  rc=$?
fi
set -e

# --- human-readable output ---
echo "==> Exit code: $rc"
echo "==> Response (stdout):"
cat "$TMP_OUT"; echo
echo "==> Logs (stderr):"
cat "$TMP_ERR"

# --- assertions: response shape (all modes) ---
ok=1
[ "$rc" -eq 0 ] || { echo "FAIL: opexec exited non-zero ($rc)" >&2; ok=0; }

IDS=()
while IFS= read -r _id; do IDS+=("$_id"); done < <(jq -r '.ids[]' "$PAYLOAD")
RESP="$(cat "$TMP_OUT")"

if [ -n "$RESP" ] && echo "$RESP" | jq -e . >/dev/null 2>&1; then
  echo "$RESP" | jq -e '.protocolVersion == 1' >/dev/null 2>&1 \
    || { echo "FAIL: protocolVersion is not 1" >&2; ok=0; }
  echo "$RESP" | jq -e '.values | type == "object" and (length >= 1)' >/dev/null 2>&1 \
    || { echo "FAIL: .values is missing or empty" >&2; ok=0; }
  if [ "${#IDS[@]}" -gt 0 ]; then
    for id in "${IDS[@]}"; do
      echo "$RESP" | jq -e --arg id "$id" '.values | has($id)' >/dev/null 2>&1 \
        || { echo "FAIL: id not present in .values: $id" >&2; ok=0; }
    done
  fi
else
  echo "FAIL: response is not valid JSON" >&2; ok=0
fi

# --- assertions: routing provenance (which backend actually served) ---
ERR_LOG="$(cat "$TMP_ERR")"
require() { # require <substring>
  printf '%s' "$ERR_LOG" | grep -qF -- "$1" \
    || { echo "FAIL: expected log to contain: $1" >&2; ok=0; }
}
forbid() { # forbid <substring>
  if printf '%s' "$ERR_LOG" | grep -qF -- "$1"; then
    echo "FAIL: expected log NOT to contain: $1" >&2; ok=0
  fi
}

case "$MODE" in
  connect)
    require "Served by: connect"
    require "OP Connect client initialized"
    forbid "1Password connected"
    forbid "falling back to Service Account"
    ;;
  serviceaccount)
    require "Served by: service-account"
    require "1Password connected"
    forbid "OP Connect client initialized"
    forbid "falling back to Service Account"
    ;;
  connect-fallback)
    require "OP Connect client initialized"
    require "Connect failed"
    require "falling back to Service Account"
    require "1Password connected"
    require "Served by: service-account (Connect had failed)"
    forbid "Served by: connect"
    ;;
esac

if [ "$ok" -eq 1 ]; then
  echo "PASS: '$MODE' validation succeeded (${#IDS[@]} ids resolved, routing verified)."
  exit 0
else
  echo "FAIL: '$MODE' validation failed." >&2
  exit 1
fi
