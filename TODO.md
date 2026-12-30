# opexec - Review Backlog / TODO

Tracking list from the full code review. Items are grouped by the original
severity labels (H = high, M = medium, L = low, N = nit, V = verify-against-contract).
As of this writing, H1, H2, M1, M2, M3, M4, L2, L3, N1 are done and V1 is
verified correct; everything else is deferred.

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
  - Surface (no fallback): malformed reference, and Connect 404/400 (reference problem).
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

- Testing / tooling
  - opexec_test.go: Connect timeout + cancel (H2), classifier table, integration.
  - e2e.sh: -connect, -serviceaccount, and -connect-fallback end-to-end validation
    with isolated env, response-shape assertions, and routing-provenance assertions.
  - e2e.sh (live fixture suite): four more modes -fixtures (exact values, 3-part +
    4-part refs, canary, BOTH backends must agree), -dupe (duplicate item titles
    must surface; must NOT fall back), -dup-field (duplicate field labels detected
    and handed to the official resolver), -missing (not-found falls back then
    fails cleanly). Driven by gitignored e2e.config.json (template:
    e2e.config.sample.json); missing config/credentials SKIP with exit 0, -strict
    makes skips fail. Fixture spec: FIXTURES.md. All four verified live against
    the Kai vault (2026-12-30).

---

## Deferred backlog

### Low
- L1 - Validate/echo ProtocolVersion (and optionally Provider). The request
  ProtocolVersion is parsed but ignored; the response always hardcodes 1. Validate the
  incoming version (reject unsupported) and echo it back.
- L4 - Trim reference strings; handle empty ids. strings.TrimSpace each ref (a stray
  leading space currently fails as "invalid reference"); optionally reject an empty/missing
  ids array rather than emitting an empty values.
- L5 - Reject unknown fields in the request JSON. Use json.Decoder.DisallowUnknownFields()
  so contract drift is noticed instead of silently accepted.

### Nits / build hygiene
- N3 - Reword confusing error string: "OP Connect the [section/]field does not exist on".
- N4 - Drop the extra trailing newline in log.Printf calls (it stacks on top of the newline
  the log package already appends), which produces blank lines.
- N5 - Clean up "var err error" in main (declared early, first used much later; the log-file
  f, err := shadows it). Declare at first use.
- N6 - Optional parallel resolution. Resolution is sequential; refs could be resolved with
  bounded goroutines + ctx for latency on large batches.

---

## Suggested next batch
1. (DONE 2026-12-30) FIXTURES.md items created in Kai; all fixture modes verified
   live. -dup-field pinned from observation: BOTH the Connect matcher and 1Password's
   official Resolve refuse ambiguous field matches, so the assertion now requires
   both to error. Live vault-title-duplicate testing was deliberately skipped
   (needs a second identically-named vault + Connect token re-scope).
2. The small polish items L1 (validate/echo ProtocolVersion), L4 (trim refs, reject
   empty ids), L5 (DisallowUnknownFields), ideally one commit each. Then the nits
   (N3, N4, N5), which touch log output that e2e.sh asserts on, and optional N6
   (bounded parallel resolution).
