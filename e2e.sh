#!/usr/bin/env bash
#
# e2e.sh - end-to-end validation runner for opexec.
#
# Core modes (need only .env credentials + payloads/payload.json):
#   ./e2e.sh -connect           -> exercise the 1Password Connect path
#   ./e2e.sh -serviceaccount    -> exercise the Service Account token path
#   ./e2e.sh -connect-fallback  -> force a dead Connect host and verify the run
#                                  transparently falls back to the Service Account
#
# Live fixture modes (need e2e.config.json + the items from FIXTURES.md;
# they SKIP with exit 0 when anything is missing, or fail under -strict):
#   ./e2e.sh -fixtures          -> exact values for unsectioned/sectioned/canary
#                                  refs, on BOTH backends, which must agree
#   ./e2e.sh -dupe              -> duplicate item titles must SURFACE as an
#                                  AMBIGUOUS_DUPLICATE_KEY per-id error; never
#                                  fall back and silently pick one
#   ./e2e.sh -dup-field         -> duplicate field labels are detected by our
#                                  matcher and fall through to the official resolver
#   ./e2e.sh -missing           -> a not-found ref falls back, then reports a
#                                  per-id NOT_FOUND on a protocol-valid run
#   ./e2e.sh -partial           -> one good + one missing id in the SAME batch:
#                                  values and per-id errors coexist (E1)
#
# Add -strict to any command to turn SKIPs into failures (for CI).
#
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$SCRIPT_DIR"

ENV_FILE=".env"
PAYLOAD="payloads/payload.json"
BIN="opexec"
CFG_FILE="e2e.config.json"
# Default unreachable Connect host (port 1: nothing listening -> instant refused).
# Override with E2E_BAD_CONNECT_HOST to simulate other failures.
BAD_CONNECT_HOST="${E2E_BAD_CONNECT_HOST:-http://127.0.0.1:1}"
# Item title the -missing mode references; it must never exist in the vault.
MISSING_ITEM="opexec-no-such-item"

usage() {
  cat >&2 <<'EOF'
Error: exactly one mode option is required (-strict optional).

Usage: ./e2e.sh (-connect | -serviceaccount | -connect-fallback |
                 -fixtures | -dupe | -dup-field | -missing | -partial) [-strict]

  -connect           Validate the 1Password Connect path
                     (needs OP_CONNECT_HOST and OP_CONNECT_TOKEN in .env)
  -serviceaccount    Validate the Service Account path
                     (needs OP_SERVICE_ACCOUNT_TOKEN in .env)
  -connect-fallback  Validate the Connect->Service-Account fallback path.
                     Forces a dead Connect host (E2E_BAD_CONNECT_HOST, default
                     http://127.0.0.1:1) and asserts the Service Account serves.
                     (needs OP_SERVICE_ACCOUNT_TOKEN in .env)
  -fixtures          Exact-value assertions for unsectioned/sectioned/canary
                     references against BOTH backends (must agree).
                     (needs e2e.config.json + fixtures, see FIXTURES.md)
  -dupe              A duplicate-titled item must surface as a per-id
                     AMBIGUOUS_DUPLICATE_KEY error and must NOT fall back to
                     the Service Account.
                     (needs e2e.config.json + fixtures, see FIXTURES.md)
  -dup-field         Two same-labeled unsectioned fields: our matcher must
                     report ambiguity and fall through to the official resolver.
                     (needs e2e.config.json + fixtures, see FIXTURES.md)
  -missing           A not-found item must fall back, then report a per-id
                     NOT_FOUND on a protocol-valid (exit 0) run and claim no
                     values for it.
                     (needs e2e.config.json + fixtures, see FIXTURES.md)
  -partial           One good and one missing id in the SAME batch: the response
                     must carry the good id's value AND the missing id's
                     NOT_FOUND error (E1 partial success).
                     (needs e2e.config.json + fixtures, see FIXTURES.md)
  -strict            Exit nonzero when a case SKIPs (for CI).

Examples:
  ./e2e.sh -connect
  ./e2e.sh -fixtures -strict
EOF
}

# --- parse arguments: exactly one mode, optional -strict ---
MODE=""
STRICT=0
set_mode() { # set_mode <flag> <mode-name>
  if [ -n "$MODE" ]; then
    echo "Error: expected exactly one mode option, got more than one." >&2
    usage; exit 2
  fi
  MODE="$2"
}
for arg in "$@"; do
  case "$arg" in
    -strict)
      if [ "$STRICT" = "1" ]; then echo "Error: -strict given twice." >&2; usage; exit 2; fi
      STRICT=1 ;;
    -connect)          set_mode "$arg" "connect" ;;
    -serviceaccount)   set_mode "$arg" "serviceaccount" ;;
    -connect-fallback) set_mode "$arg" "connect-fallback" ;;
    -fixtures)         set_mode "$arg" "fixtures" ;;
    -dupe)             set_mode "$arg" "dupe" ;;
    -dup-field)        set_mode "$arg" "dup-field" ;;
    -missing)          set_mode "$arg" "missing" ;;
    -partial)          set_mode "$arg" "partial" ;;
    *) echo "Error: unknown option '$arg'." >&2; usage; exit 2 ;;
  esac
done
if [ -z "$MODE" ]; then
  echo "Error: a mode option is required." >&2
  usage; exit 2
fi

# --- preflight ---
[ -f "$ENV_FILE" ] || { echo "Error: $ENV_FILE not found in $SCRIPT_DIR" >&2; exit 1; }
case "$MODE" in
  connect|serviceaccount|connect-fallback)
    [ -f "$PAYLOAD" ] || { echo "Error: $PAYLOAD not found" >&2; exit 1; }
    ;;
esac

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

# --- credential helpers ---
# Legacy modes require their credentials (hard error, as before). Fixture
# modes degrade to SKIP instead.
load_connect_env() {
  OP_CONNECT_HOST="$(get_env_var OP_CONNECT_HOST)"
  OP_CONNECT_TOKEN="$(get_env_var OP_CONNECT_TOKEN)"
  [ -n "$OP_CONNECT_HOST" ]  || { echo "Error: OP_CONNECT_HOST missing/empty in $ENV_FILE" >&2; exit 1; }
  [ -n "$OP_CONNECT_TOKEN" ] || { echo "Error: OP_CONNECT_TOKEN missing/empty in $ENV_FILE" >&2; exit 1; }
}
load_sa_env() {
  OP_SERVICE_ACCOUNT_TOKEN="$(get_env_var OP_SERVICE_ACCOUNT_TOKEN)"
  [ -n "$OP_SERVICE_ACCOUNT_TOKEN" ] || { echo "Error: OP_SERVICE_ACCOUNT_TOKEN missing/empty in $ENV_FILE" >&2; exit 1; }
}
have_connect_env() {
  OP_CONNECT_HOST="$(get_env_var OP_CONNECT_HOST)"
  OP_CONNECT_TOKEN="$(get_env_var OP_CONNECT_TOKEN)"
  [ -n "$OP_CONNECT_HOST" ] && [ -n "$OP_CONNECT_TOKEN" ]
}
have_sa_env() {
  OP_SERVICE_ACCOUNT_TOKEN="$(get_env_var OP_SERVICE_ACCOUNT_TOKEN)"
  [ -n "$OP_SERVICE_ACCOUNT_TOKEN" ]
}

# --- temp files (all removed on exit) ---
TMPS=""
mktmp() { local f; f="$(mktemp)"; TMPS="$TMPS $f"; printf '%s' "$f"; }
trap 'rm -f $TMPS' EXIT

# --- build (always test current code) ---
echo "==> go build -o $BIN ."
go build -o "$BIN" .

# --- the runner: isolated env per backend, payload to stdin, both streams captured ---
run_opexec() { # run_opexec <connect|serviceaccount|fallback|dead-fallback> <payload-file>
  local backend="$1" payload="$2"
  TMP_OUT="$(mktmp)"; TMP_ERR="$(mktmp)"
  set +e
  case "$backend" in
    connect)
      env \
        -u OP_SERVICE_ACCOUNT_TOKEN \
        OP_CONNECT_HOST="$OP_CONNECT_HOST" \
        OP_CONNECT_TOKEN="$OP_CONNECT_TOKEN" \
        "./$BIN" -file < "$payload" >"$TMP_OUT" 2>"$TMP_ERR" ;;
    serviceaccount)
      env \
        -u OP_CONNECT_HOST -u OP_CONNECT_TOKEN \
        OP_SERVICE_ACCOUNT_TOKEN="$OP_SERVICE_ACCOUNT_TOKEN" \
        "./$BIN" -file < "$payload" >"$TMP_OUT" 2>"$TMP_ERR" ;;
    fallback)
      # All three present so the fallback is reachable: asserts about what the
      # classifier does (or refuses to do) with the Service Account in play.
      env \
        OP_CONNECT_HOST="$OP_CONNECT_HOST" \
        OP_CONNECT_TOKEN="$OP_CONNECT_TOKEN" \
        OP_SERVICE_ACCOUNT_TOKEN="$OP_SERVICE_ACCOUNT_TOKEN" \
        "./$BIN" -file < "$payload" >"$TMP_OUT" 2>"$TMP_ERR" ;;
    dead-fallback)
      # Connect host is dead so the primary path MUST fail and fall back to SA.
      env \
        OP_CONNECT_HOST="$BAD_CONNECT_HOST" \
        OP_CONNECT_TOKEN="e2e-fallback-probe" \
        OP_SERVICE_ACCOUNT_TOKEN="$OP_SERVICE_ACCOUNT_TOKEN" \
        "./$BIN" -file < "$payload" >"$TMP_OUT" 2>"$TMP_ERR" ;;
    *)
      echo "internal error: unknown backend '$backend'" >&2; exit 2 ;;
  esac
  rc=$?
  set -e
}

show_output() {
  echo "==> Exit code: $rc"
  echo "==> Response (stdout):"
  cat "$TMP_OUT"; echo
  echo "==> Logs (stderr):"
  cat "$TMP_ERR"
}

capture() {
  RESP="$(cat "$TMP_OUT")"
  ERR_LOG="$(cat "$TMP_ERR")"
}

ok=1
skipped=0
fail() { echo "FAIL: $1" >&2; ok=0; }
require() { # require <substring>  (must appear in stderr log)
  printf '%s' "$ERR_LOG" | grep -qF -- "$1" \
    || fail "expected log to contain: $1"
}
forbid() { # forbid <substring>    (must NOT appear in stderr log)
  if printf '%s' "$ERR_LOG" | grep -qF -- "$1"; then
    fail "expected log NOT to contain: $1"
  fi
}
expect_json_shape() {
  if [ -z "$RESP" ] || ! echo "$RESP" | jq -e . >/dev/null 2>&1; then
    fail "response is not valid JSON"; return
  fi
  echo "$RESP" | jq -e '.protocolVersion == 1' >/dev/null 2>&1 \
    || fail "protocolVersion is not 1"
  echo "$RESP" | jq -e '.values | type == "object" and (length >= 1)' >/dev/null 2>&1 \
    || fail ".values is missing or empty"
}
expect_id_present() { # expect_id_present <id>
  echo "$RESP" | jq -e --arg id "$1" '.values | has($id)' >/dev/null 2>&1 \
    || { echo "FAIL: id not present in .values: $1" >&2; ok=0; }
}
expect_id_value() { # expect_id_value <id> <exact expected value>
  local got
  got="$(echo "$RESP" | jq -r --arg id "$1" '.values[$id] // empty')"
  [ "$got" = "$2" ] || fail "value for $1 = '$got', want '$2'"
}
expect_id_error_code() { # expect_id_error_code <id> <expected wire code>
  local got
  got="$(echo "$RESP" | jq -r --arg id "$1" '.errors[$id].code // empty')"
  [ "$got" = "$2" ] || fail "error code for $1 = '$got', want '$2'"
}
expect_id_absent() { # expect_id_absent <id>  (must NOT be in .values)
  echo "$RESP" | jq -e --arg id "$1" '.values | has($id) | not' >/dev/null 2>&1 \
    || { echo "FAIL: id unexpectedly present in .values: $1" >&2; ok=0; }
}

finish() { # finish <detail-for-pass-line>
  if [ "$ok" -eq 1 ]; then
    if [ "$skipped" = "1" ]; then
      echo "PASS: '$MODE' validation succeeded ($1; completed with SKIPs)."
    else
      echo "PASS: '$MODE' validation succeeded ($1)."
    fi
    exit 0
  else
    echo "FAIL: '$MODE' validation failed." >&2
    exit 1
  fi
}

hard_skip() { # hard_skip <reason> - whole run cannot proceed
  echo "SKIP: $1"
  if [ "$STRICT" = "1" ]; then
    echo "FAIL: -strict treats skips as failures" >&2
    exit 1
  fi
  exit 0
}
soft_skip() { # soft_skip <reason> - one sub-case skipped, others still ran
  echo "SKIP: $1"
  skipped=1
}

# --- fixture-mode config (jq; SKIP when absent) ---
CFG=""
if [ -f "$CFG_FILE" ]; then
  command -v jq >/dev/null 2>&1 || hard_skip "jq is not installed but $CFG_FILE exists"
  CFG="$(cat "$CFG_FILE")"
fi
cfg() { # cfg <jq-filter> -> value or empty
  [ -n "$CFG" ] || { printf '%s' ""; return 0; }
  printf '%s' "$CFG" | jq -r "${1} // empty" 2>/dev/null || printf '%s' ""
}
mkpayload() { # mkpayload <id>... -> payload file path with provider=opexec
  local f ids="[]" id
  f="$(mktmp)"
  for id in "$@"; do
    ids="$(printf '%s' "$ids" | jq --arg i "$id" '. + [$i]')"
  done
  jq -n --argjson ids "$ids" '{protocolVersion: 1, provider: "opexec", ids: $ids}' > "$f"
  printf '%s' "$f"
}
count_ids() { jq -r '.ids | length' "$1"; }

case "$MODE" in
  # ------------------------------------------------------------------ legacy
  connect)
    load_connect_env
    echo "==> Running '$MODE' mode (stdout captured, stderr shown, logs also to opexec.log)"
    run_opexec connect "$PAYLOAD"
    show_output
    [ "$rc" -eq 0 ] || fail "opexec exited non-zero ($rc)"
    IDS=()
    while IFS= read -r _id; do IDS+=("$_id"); done < <(jq -r '.ids[]' "$PAYLOAD")
    capture
    expect_json_shape
    if [ "${#IDS[@]}" -gt 0 ]; then
      for id in "${IDS[@]}"; do expect_id_present "$id"; done
    fi
    require "Served by: connect"
    require "OP Connect client initialized"
    forbid "1Password connected"
    forbid "falling back to Service Account"
    finish "${#IDS[@]} ids resolved, routing verified"
    ;;
  serviceaccount)
    load_sa_env
    echo "==> Running '$MODE' mode (stdout captured, stderr shown, logs also to opexec.log)"
    run_opexec serviceaccount "$PAYLOAD"
    show_output
    [ "$rc" -eq 0 ] || fail "opexec exited non-zero ($rc)"
    IDS=()
    while IFS= read -r _id; do IDS+=("$_id"); done < <(jq -r '.ids[]' "$PAYLOAD")
    capture
    expect_json_shape
    if [ "${#IDS[@]}" -gt 0 ]; then
      for id in "${IDS[@]}"; do expect_id_present "$id"; done
    fi
    require "Served by: service-account"
    require "1Password connected"
    forbid "OP Connect client initialized"
    forbid "falling back to Service Account"
    finish "${#IDS[@]} ids resolved, routing verified"
    ;;
  connect-fallback)
    load_sa_env
    echo "==> Running '$MODE' mode (stdout captured, stderr shown, logs also to opexec.log)"
    run_opexec dead-fallback "$PAYLOAD"
    show_output
    [ "$rc" -eq 0 ] || fail "opexec exited non-zero ($rc)"
    IDS=()
    while IFS= read -r _id; do IDS+=("$_id"); done < <(jq -r '.ids[]' "$PAYLOAD")
    capture
    expect_json_shape
    if [ "${#IDS[@]}" -gt 0 ]; then
      for id in "${IDS[@]}"; do expect_id_present "$id"; done
    fi
    require "OP Connect client initialized"
    require "Connect failed"
    require "falling back to Service Account"
    require "1Password connected"
    require "Served by: service-account (Connect had failed)"
    forbid "Served by: connect"
    finish "${#IDS[@]} ids resolved, routing verified"
    ;;
  # ----------------------------------------------------------------- fixture
  fixtures)
    command -v jq >/dev/null 2>&1 || hard_skip "jq is not installed"
    VAULT="$(cfg '.vault')"
    [ -n "$VAULT" ] || hard_skip "no 'vault' in $CFG_FILE (copy e2e.config.sample.json; see FIXTURES.md)"
    SECTION_ITEM="$(cfg '.fixtures.section_item')"
    [ -n "$SECTION_ITEM" ] || hard_skip "no fixtures.section_item in $CFG_FILE (see FIXTURES.md)"
    EXP_PLAIN="$(cfg '.expected.plain')";        [ -n "$EXP_PLAIN" ]    || EXP_PLAIN="outside"
    EXP_SECTIONED="$(cfg '.expected.sectioned')";[ -n "$EXP_SECTIONED" ]|| EXP_SECTIONED="inside"
    EXP_CANARY="$(cfg '.expected.canary')";      [ -n "$EXP_CANARY" ]   || EXP_CANARY="opexec-fixture-v1"
    REF_PLAIN="op://$VAULT/$SECTION_ITEM/username"
    REF_SECTIONED="op://$VAULT/$SECTION_ITEM/Login/username"
    REF_CANARY="op://$VAULT/$SECTION_ITEM/marker"
    IDS_ARGS=("$REF_PLAIN" "$REF_SECTIONED" "$REF_CANARY")
    SIMPLE_ITEM="$(cfg '.fixtures.simple_item')"
    SIMPLE_FIELD="$(cfg '.fixtures.simple_field')"
    REF_SIMPLE=""
    if [ -n "$SIMPLE_ITEM" ] && [ -n "$SIMPLE_FIELD" ]; then
      REF_SIMPLE="op://$VAULT/$SIMPLE_ITEM/$SIMPLE_FIELD"
      IDS_ARGS+=("$REF_SIMPLE")
    else
      soft_skip "fixtures.simple_item/simple_field not configured (optional presence check skipped)"
    fi
    FIX_PAYLOAD="$(mkpayload "${IDS_ARGS[@]}")"

    ran=0
    if have_connect_env; then
      echo "==> Running '$MODE' on the connect backend"
      run_opexec connect "$FIX_PAYLOAD"
      show_output
      [ "$rc" -eq 0 ] || fail "connect backend exited non-zero ($rc)"
      capture
      expect_json_shape
      for id in "${IDS_ARGS[@]}"; do expect_id_present "$id"; done
      expect_id_value "$REF_PLAIN"    "$EXP_PLAIN"
      expect_id_value "$REF_SECTIONED" "$EXP_SECTIONED"
      expect_id_value "$REF_CANARY"   "$EXP_CANARY"
      require "Served by: connect"
      forbid "falling back to Service Account"
      ran=$((ran+1))
    else
      soft_skip "connect credentials missing in $ENV_FILE (connect half of '$MODE' not run)"
    fi
    if have_sa_env; then
      echo "==> Running '$MODE' on the service-account backend"
      run_opexec serviceaccount "$FIX_PAYLOAD"
      show_output
      [ "$rc" -eq 0 ] || fail "service-account backend exited non-zero ($rc)"
      capture
      expect_json_shape
      for id in "${IDS_ARGS[@]}"; do expect_id_present "$id"; done
      expect_id_value "$REF_PLAIN"    "$EXP_PLAIN"
      expect_id_value "$REF_SECTIONED" "$EXP_SECTIONED"
      expect_id_value "$REF_CANARY"   "$EXP_CANARY"
      require "Served by: service-account"
      forbid "falling back to Service Account"
      ran=$((ran+1))
    else
      soft_skip "service-account token missing in $ENV_FILE (service-account half of '$MODE' not run)"
    fi
    [ "$ran" -gt 0 ] || hard_skip "no backend credentials available for '$MODE'"
    finish "$(count_ids "$FIX_PAYLOAD") fixture ids verified on $ran backend(s)"
    ;;
  dupe)
    command -v jq >/dev/null 2>&1 || hard_skip "jq is not installed"
    VAULT="$(cfg '.vault')"
    [ -n "$VAULT" ] || hard_skip "no 'vault' in $CFG_FILE (see FIXTURES.md)"
    DUPE_ITEM="$(cfg '.fixtures.dupe_item')"
    [ -n "$DUPE_ITEM" ] || hard_skip "no fixtures.dupe_item in $CFG_FILE (create the two opexec-dupe items per FIXTURES.md)"
    have_connect_env || hard_skip "connect credentials missing in $ENV_FILE"
    # The Service Account token must be present for this test to MEAN anything:
    # the whole point is that ambiguity must NOT be rescued by the fallback.
    have_sa_env || hard_skip "service-account token missing in $ENV_FILE (the no-fallback assertion is meaningless without it)"
    DUPE_REF="op://$VAULT/$DUPE_ITEM/token"
    FIX_PAYLOAD="$(mkpayload "$DUPE_REF")"
    echo "==> Running '$MODE' (duplicate item titles must surface, all backends configured)"
    run_opexec fallback "$FIX_PAYLOAD"
    show_output
    capture
    # E1: ambiguity is a per-id outcome now. The run is protocol-valid (exit 0)
    # and the response must diagnose the id as ambiguous; the M2 guarantee is
    # that the Service Account is never consulted on ambiguity.
    [ "$rc" -eq 0 ] || fail "duplicate-titled item run exited $rc (expected exit 0 with a per-id error)"
    echo "$RESP" | jq -e . >/dev/null 2>&1 || fail "response is not valid JSON"
    echo "$RESP" | jq -e '.protocolVersion == 1' >/dev/null 2>&1 || fail "protocolVersion is not 1"
    expect_id_error_code "$DUPE_REF" "AMBIGUOUS_DUPLICATE_KEY"
    expect_id_absent "$DUPE_REF"
    require "items titled"
    require "Resolution summary:"
    forbid "falling back to Service Account"
    forbid "Served by: service-account"
    forbid "1Password connected"
    finish "duplicate title surfaced as AMBIGUOUS_DUPLICATE_KEY without fallback"
    ;;
  dup-field)
    command -v jq >/dev/null 2>&1 || hard_skip "jq is not installed"
    VAULT="$(cfg '.vault')"
    [ -n "$VAULT" ] || hard_skip "no 'vault' in $CFG_FILE (see FIXTURES.md)"
    SECTION_ITEM="$(cfg '.fixtures.section_item')"
    [ -n "$SECTION_ITEM" ] || hard_skip "no fixtures.section_item in $CFG_FILE (see FIXTURES.md)"
    have_connect_env || hard_skip "connect credentials missing in $ENV_FILE"
    have_sa_env || hard_skip "service-account token missing in $ENV_FILE"
    DUPFIELD_REF="op://$VAULT/$SECTION_ITEM/dup"
    FIX_PAYLOAD="$(mkpayload "$DUPFIELD_REF")"
    echo "==> Running '$MODE' (ambiguous field must fall through to the official resolver)"
    run_opexec fallback "$FIX_PAYLOAD"
    show_output
    capture
    # E1: both resolvers refuse, so the id ends up as a per-id error on an
    # otherwise protocol-valid (exit 0) run.
    [ "$rc" -eq 0 ] || fail "ambiguous field run exited $rc (expected exit 0 with a per-id error)"
    echo "$RESP" | jq -e . >/dev/null 2>&1 || fail "response is not valid JSON"
    expect_id_error_code "$DUPFIELD_REF" "AMBIGUOUS_DUPLICATE_KEY"
    expect_id_absent "$DUPFIELD_REF"
    require "more than one field matched"
    require "falling back to Service Account"
    require "1Password connected"
    # Pinned 2026-12-30 from the live run: 1Password's official Resolve ALSO
    # refuses ambiguous field matches ("more than one field matched the
    # secret reference"), so the fallback surfaces the same error instead of
    # ever picking a winner. Both backends must refuse.
    require "more than one field matched the secret reference"
    forbid "Served by: connect"
    forbid "Served by: service-account"
    finish "field ambiguity refused by both resolvers, reported as AMBIGUOUS_DUPLICATE_KEY"
    ;;
  missing)
    command -v jq >/dev/null 2>&1 || hard_skip "jq is not installed"
    VAULT="$(cfg '.vault')"
    [ -n "$VAULT" ] || hard_skip "no 'vault' in $CFG_FILE (see FIXTURES.md)"
    have_connect_env || hard_skip "connect credentials missing in $ENV_FILE"
    have_sa_env || hard_skip "service-account token missing in $ENV_FILE"
    MISSING_REF="op://$VAULT/$MISSING_ITEM/field"
    FIX_PAYLOAD="$(mkpayload "$MISSING_REF")"
    echo "==> Running '$MODE' (not-found must fall back, then report NOT_FOUND per-id)"
    run_opexec fallback "$FIX_PAYLOAD"
    show_output
    capture
    # E1: a genuinely missing reference is a per-id NOT_FOUND on a
    # protocol-valid (exit 0) run; it must claim no values.
    [ "$rc" -eq 0 ] || fail "not-found reference run exited $rc (expected exit 0 with a per-id NOT_FOUND)"
    echo "$RESP" | jq -e . >/dev/null 2>&1 || fail "response is not valid JSON"
    expect_id_error_code "$MISSING_REF" "NOT_FOUND"
    expect_id_absent "$MISSING_REF"
    require "no item titled"
    require "falling back to Service Account"
    require "1Password connected"
    forbid "Served by:"
    finish "not-found fell back and reported NOT_FOUND"
    ;;
  partial)
    command -v jq >/dev/null 2>&1 || hard_skip "jq is not installed"
    VAULT="$(cfg '.vault')"
    [ -n "$VAULT" ] || hard_skip "no 'vault' in $CFG_FILE (see FIXTURES.md)"
    SECTION_ITEM="$(cfg '.fixtures.section_item')"
    [ -n "$SECTION_ITEM" ] || hard_skip "no fixtures.section_item in $CFG_FILE (see FIXTURES.md)"
    have_connect_env || hard_skip "connect credentials missing in $ENV_FILE"
    have_sa_env || hard_skip "service-account token missing in $ENV_FILE"
    EXP_CANARY="$(cfg '.expected.canary')"; [ -n "$EXP_CANARY" ] || EXP_CANARY="opexec-fixture-v1"
    # E1's core promise: one healthy id and one missing id in the SAME batch.
    # The good id must be served (by Connect, never re-fetched on the
    # fallback) while the missing id is reported as a per-id NOT_FOUND.
    GOOD_REF="op://$VAULT/$SECTION_ITEM/marker"
    BAD_REF="op://$VAULT/$MISSING_ITEM/field"
    FIX_PAYLOAD="$(mkpayload "$GOOD_REF" "$BAD_REF")"
    echo "==> Running '$MODE' (values and per-id errors must coexist in one response)"
    run_opexec fallback "$FIX_PAYLOAD"
    show_output
    capture
    [ "$rc" -eq 0 ] || fail "mixed batch exited $rc (expected exit 0)"
    echo "$RESP" | jq -e . >/dev/null 2>&1 || fail "response is not valid JSON"
    echo "$RESP" | jq -e '.protocolVersion == 1' >/dev/null 2>&1 || fail "protocolVersion is not 1"
    expect_id_value "$GOOD_REF" "$EXP_CANARY"
    expect_id_error_code "$BAD_REF" "NOT_FOUND"
    expect_id_absent "$BAD_REF"
    require "no item titled"
    require "falling back to Service Account"
    require "1Password connected"
    require "Resolution summary: connect=1, service-account=0, errors=1 of 2 ids"
    forbid "Served by:"
    finish "partial batch served the good id and reported NOT_FOUND for the bad one"
    ;;
esac
