# opexec - Review Backlog / TODO

Tracking list from the full code review. Items are grouped by the original
severity labels (H = high, M = medium, L = low, N = nit, V = verify-against-contract).
As of this writing, H1, H2, M1, M2, M3, M4, L1, L2, L3, L4, L5, N1, N3, N4,
N5, E1 are done and V1 is verified correct. The backlog is fully closed;
N6 was considered and deliberately rejected (see Rejected).

---

## Done

- H1 - Real context for the Service Account path.
  GetSecretFromOP now calls Resolve(ctx, ref) instead of context.TODO(), so the
  overall deadline actually governs the SDK (the SDK threads ctx down to the Extism core).
  Added a per-reference ctx.Err() bail so a batch stops promptly on cancellation.

- H2 - Bound the un-cancellable Connect call.
  GetSecretFromConnect takes a ctx and wraps the blocking conn.GetItem in
  callWithDeadline[T] (goroutine + select on ctx.Done()), because the Connect SDK
  exposes no context-aware method and uses http.DefaultClient (no timeout). A hung
  Connect server can no longer block past the deadline.
  - Added -timeout flag (default 9s, kept just below OpenClaw timeoutMs: 10000).
  - Per-backend child deadlines: Connect primary is capped at timeout*3/5 so a slow
    Connect cannot starve the fallback; the fallback / SA-only path uses the remaining budget.

- M1 - Error-type-aware Connect -> Service Account fallback.
  Added sentinels (errReferenceInvalid, errFieldNotFound, errFieldAmbiguous) and
  shouldFallbackToServiceAccount(err):
  - Fall back: our field-matching failures (the official Resolve may succeed where our
    heuristic mis-fires), Connect 401/403 (bad Connect creds), Connect >=500, ctx
    deadline/cancel, and unknown/transport errors (default = resilient).
    UPDATE 2026-12-31 (maintainer-confirmed, commit 8122b32): Connect 404 also
    falls back. Connect tokens are vault-scoped and can lag cloud edits, so a
    404 is often Connect blindness rather than a bad reference - the same class
    as errItemNotFound, which was always fallback-eligible. A 404 stays
    reference-shaped: isConnectInfraFailure(404) = false, so it is collected
    per-id and can never abort the batch.
  - Surface (no fallback): malformed reference, and Connect 400 (reference problem).
  - main logs provenance: "Served by: connect" / "Served by: service-account" /
    "Connect failed (...); falling back..." + "Served by: service-account (Connect had failed)".
  - Tests: TestShouldFallbackToServiceAccount (table), TestConnectErrorClassificationIntegration
    (httptest 500 vs 404). e2e.sh -connect-fallback proves the path live.

- N2 (partial) - removed the leftover alias comment above the connect import.

- L2 - Untracked logFile.log (git rm --cached + .gitignore entry). Decision: the copy
  still in git history leaks only one reference name (op://Kai/Twilio/credential), no
  secret values, so history will NOT be scrubbed.

- L3 - Log file permissions tightened 0666 -> 0600 (opexec.go os.OpenFile for opexec.log).
  Note: permissions apply at creation only; delete an existing opexec.log to re-create it
  with the owner-only mode.

- N1 - go mod tidy. connect-sdk-go and onepassword-sdk-go are now direct requires.

- V1 (resolved) - Response keying confirmed against the contract by the maintainer: the
  response maps each requested id (the op:// reference) to its secret value, which is
  what the code does. payloads/example_response_payload.json previously keyed values by a
  config path ("providers/openai/apiKey"), which was a stale doc artifact; it now mirrors
  the request id instead.

- M4/M3 - Extracted the pure logic out of GetSecretFromConnect with no behavior
  change: parseReference(ref) returns a secretReference (vault/item/section/field),
  and findMatchingField(item, ref) returns the single matching field or the
  errFieldNotFound/errFieldAmbiguous sentinel. The implicit "add more" Connect
  section literal is now the named constant implicitSectionID with an explanatory
  comment. Covered by table-driven TestParseReference and TestFindMatchingField.

- M2 - Explicit vault/item resolution replaces conn.GetItem's opaque
  title-or-UUID guesswork: resolveVaultID/resolveItem look titles up via
  GetVaultsByTitle/GetItemsByTitle and classify the result with new sentinels
  (errVaultNotFound/errVaultAmbiguous/errItemNotFound/errItemAmbiguous).
  Ambiguity now SURFACES instead of falling back, closing the path where a
  duplicate title made Connect refuse and the Service Account fallback then
  silently picked a winner. Not-found keeps falling back (our title filter may
  differ from the official Resolve). ID-shaped (26-char lowercase alnum) parts
  resolve directly via GetItemByUUID, mirroring the SDK's isValidUUID. The
  item cache is keyed by resolved vault ID and vault titles are cached per run.
  Note: reference parsing still assumes vault/item titles contain no slash.
  Tests: TestConnectResolutionClassification (httptest ambiguity/not-found/
  happy-path/direct-ID) plus five new classifier table rows.

- L1 - protocolVersion is now validated and echoed. It is OPENCLAW's exec
  protocol envelope version (Gateway-sent; see
  https://docs.openclaw.ai/gateway/secrets/secretref-contract), not opexec's
  own version. validateRequest() rejects anything other than the one
  implemented version (supportedProtocolVersion = 1), including a missing or
  zero version, BEFORE any credential check or network call; the response now
  echoes req.ProtocolVersion instead of hardcoding 1. The provider alias is
  deliberately unvalidated (per the contract it is the operator-chosen
  secrets.providers.<alias> name). Tests: TestValidateRequest + direct-binary
  rejection checks + all e2e modes assert the echoed protocolVersion == 1.

- L4 - References are normalized once in main via normalizeRefs() (surrounding
  whitespace trimmed, inner whitespace preserved as legal title content), so
  BOTH backends resolve identical strings and responses key on the canonical
  (trimmed) id. Empty/missing ids arrays and empty/whitespace-only entries are
  refused by validateRequest() before credentials or network. Honest scope
  note: OpenClaw cannot itself send whitespace in ids (exec id pattern
  ^[A-Za-z0-9][A-Za-z0-9._:/#-]{0,255}$), so trimming is defense-in-depth for
  hand-edited payloads/CLI callers, not a live-contract fix. Tests:
  TestValidateRequest (11 cases incl. nil/empty/whitespace ids) +
  TestNormalizeRefs (5 cases) + direct-binary probes (padded ref resolved with
  canonical keys; no-ids and blank-id requests refused exit 1).

- L5 - Request JSON is parsed strictly via decodeRequest() (json.Decoder +
  DisallowUnknownFields + trailing-data guard): unknown fields, typos like
  "id" for "ids", and future/foreign fields are rejected by NAME at parse
  time, before credentials or network. Decision (maintainer): hard-reject over
  tolerate-and-warn - answering a request containing directives we do not
  understand risks quietly not honoring caller-requested behavior; additive
  protocol changes are supposed to bump protocolVersion, which L1 already
  polices. Caveat commented: encoding/json field matching is case-insensitive,
  so foreign NAMES are caught but odd casing still binds. One deliberate
  wording change: truncated JSON now reports "unexpected EOF" (Decoder)
  instead of "unexpected end of JSON input" (Unmarshal); pinned in test.
  Tests: TestDecodeRequest (11 cases) + direct-binary probes (typo id,
  unknown field, trailing document all exit 1).

- Documentation discoveries (docs.openclaw.ai SecretRef contract, 2026-12-30):
  - V1 further confirmed from source: response values are keyed by the request
    id string (the docs example keys by config path only because that is what
    its example ids are).
  - Candidate item E1 (DONE, see above) - per-id errors. The contract allows
    partial success: { "values": {...}, "errors": { "<id>": { "code":
    "NOT_FOUND" } } }. OpenClaw displays codes NOT_FOUND and
    AMBIGUOUS_DUPLICATE_KEY (other codes are accepted but hidden for
    secret-safety). Implemented 2026-12-30.
  - Exec provider timeoutMs DEFAULTS TO 5000 (opexec's -timeout default is 9s).
    The local OpenClaw config sets timeoutMs: 10000, so we are safe, but a
    forker who omits it will be killed at 5s. Worth a README note in the L-batch.

- N3/N4/N5 - cosmetic polish (bundled):
  - N3: field-not-found error reworded from "OP Connect the [section/]field
    does not exist on %s" (placeholder syntax leaked into production) to
    "OP Connect could not find the requested field on the item for %s". The
    ambiguous sibling was left alone (e2e asserts on it; it already read
    fine). No test asserted the old wording.
  - N4: dropped the stray trailing \n in the two log.Printf calls (the log
    package already appends one, so each produced a blank line in stderr and
    opexec.log); the arg-less "Got the secret values." Printf became Println.
  - N5: removed main()'s early "var err error"; err is now declared at first
    use (rawInput read), and the log-file block's f, err := is a plain
    idiomatic block-local.
  - README: warns that OpenClaw's exec timeoutMs DEFAULTS TO 5000 while
    opexec -timeout defaults to 9s; dropping the config line gets opexec
    killed mid-retrieval at 5s.

- E1 - Per-id errors per the SecretRef contract: one bad id no longer
  poisons the batch. Both backends now return a backendOutcome (per-id
  Values/Errors; backend-level failures come back as the function's separate
  error return - the initially drafted BatchErr field was dead code and has
  been removed); main orchestrates
  the Connect pass, logs each per-id failure with full detail, retries ONLY
  the failed, policy-eligible ids against the Service Account (proven by the
  "Connect left N of M id(s)" line and the -partial mode), and emits
  { values, errors } where errors maps each failed id to a wire code.
  Decisions (maintainer): (a) well-formed response = exit 0 - nonzero exits
  are reserved for envelope failures and backend death; (b) retry failed ids
  only (dead-Connect still re-runs the whole batch, so -connect-fallback is
  bit-identical and M2's no-fallback-on-ambiguity guarantee is untouched);
  (c) Service Account Resolve text is classified via classifySAError with
  substrings pinned from live runs ("no item matched", "cannot be found",
  "more than one ... matched"); drift lands on the hidden PROVIDER_ERROR
  and the e2e code assertions catch it. Codes: NOT_FOUND and
  AMBIGUOUS_DUPLICATE_KEY (OpenClaw-rendered), INVALID_REFERENCE and
  PROVIDER_ERROR (accepted-but-hidden). No message on the wire
  (secret-safety); opexec.log keeps the full diagnosis. New isConnectInfraFailure
  splits backend-level failures (transport/401/403/5xx/deadline -> batch
  exit 1, old behavior) from reference-shaped ones (sentinels, per-ref
  404/400 -> per-id). Partial/mixed runs log "Resolution summary: connect=N,
  service-account=M, errors=E of T ids" instead of a "Served by:" line.
  Tests: TestErrorCodeFor, TestClassifySAError, TestIDsNeedingFallback
  (incl. deterministic request-order retry), TestIsConnectInfraFailure,
  TestLogProvenance, TestResponseMarshaling (exact wire shape),
  TestGetSecretFromConnectMixedBatch (good+dupe coexist, httptest; stub IDs
  must be exactly 26 chars or the SDK's GetItem loops in title fallback).
  TestConnectResolutionClassification / TestConnectErrorClassificationIntegration
  reworked for per-id outcomes. e2e: -dupe/-missing/-dup-field flipped from
  rc!=0 to rc==0 + jq assertions on errors[id].code; new -partial mode
  (good + missing in one batch: value and NOT_FOUND coexist). 8/8 modes
  verified live (2026-12-30). Docs: README SecretRef section,
  payloads/example_response_payload.json, FIXTURES.md, e2e.sh usage.

- Post-E1 hardening (2026-12-30/31, second-agent review, commits 8122b32 +
  693b5d9; maintainer-verified and confirmed):
  - Standalone Connect now gets the FULL -timeout budget; the 3/5 cap applies
    only when a Service Account fallback actually exists (was silently
    cutting Connect-only setups to 5.4s of 9s).
  - A blown ctx during the SA path's Resolve is a batch error (exit 1), not a
    laundered per-id PROVIDER_ERROR with exit 0.
  - parseReference rejects empty/whitespace path segments (op://V/I/,
    op://V/I//field, etc.), closing two silent-wrong-resolution paths;
    TestParseReference re-pinned accordingly.
  - normalizeRefs deduplicates ids in first-seen order (no redundant Resolve
    calls or duplicate log lines for repeated ids).
  - Connect 404 is fallback-eligible (see the M1 UPDATE note).
  - mergeSAFallback: if the SA fallback dies but Connect already resolved at
    least one secret, the healthy secrets are kept and the retried ids carry
    the SA failure per-id (exit 0); with zero resolved values it still exits 1.
  - Dead backendOutcome fields (BatchErr, saAttempt) removed.
  - README rewritten for accuracy (standalone Connect, exit-with-no-JSON on
    blown -timeout, setup/CLI reference, contributor notes). Unit suite (117
    subtests) + all 8 e2e modes verified green after the changes.

- Testing / tooling
  - opexec_test.go: Connect timeout + cancel (H2), classifier table, integration.
  - e2e.sh: -connect, -serviceaccount, and -connect-fallback end-to-end validation
    with isolated env, response-shape assertions, and routing-provenance assertions.
  - e2e.sh (live fixture suite): five modes -fixtures (exact values, 3-part +
    4-part refs, canary, BOTH backends must agree), -dupe (duplicate item
    titles must surface as per-id AMBIGUOUS_DUPLICATE_KEY; must NOT fall
    back), -dup-field (duplicate field labels detected and handed to the
    official resolver), -missing (not-found falls back then reports per-id
    NOT_FOUND), -partial (good + missing in one batch: values and per-id
    errors coexist). Driven by gitignored e2e.config.json (template:
    e2e.config.sample.json); missing config/credentials SKIP with exit 0, -strict
    makes skips fail. Fixture spec: FIXTURES.md. All five verified live against
    the Kai vault (2026-12-30).

---

## Deferred backlog

(none - the backlog was fully worked through on 2026-12-30)

---

## Rejected (with reasons)

- N6 - Bounded parallel resolution (refs resolved with bounded goroutines +
  ctx instead of sequentially). Rejected 2026-12-30 (maintainer decision):
  OpenClaw's real exec batches are a handful of ids per call, so the latency
  win does not justify the goroutine plumbing and shared-cache locking it
  would add. Revisit only if real batch latency is ever observed.

Completed earlier: FIXTURES.md items created in Kai; all fixture modes verified
live; -dup-field pinned from observation (BOTH resolvers refuse ambiguous field
matches). Live vault-title-duplicate testing deliberately skipped (needs a
second identically-named vault + Connect token re-scope).
