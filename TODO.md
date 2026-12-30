# opexec - Review Backlog / TODO

Tracking list from the full code review. Items are grouped by the original
severity labels (H = high, M = medium, L = low, N = nit, V = verify-against-contract).
As of this writing, H1, H2, M1, L2, L3, N1 are done and V1 is verified correct;
everything else is deferred.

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

- Testing / tooling
  - opexec_test.go: Connect timeout + cancel (H2), classifier table, integration.
  - e2e.sh: -connect, -serviceaccount, and -connect-fallback end-to-end validation
    with isolated env, response-shape assertions, and routing-provenance assertions.

---

## Deferred backlog

### Medium
- M2 - Duplicate item/vault title disambiguation. conn.GetItem(item, vault) relies on
  the SDK title-or-UUID resolution; two items with the same title (or two vaults with the
  same title) can silently resolve to the wrong one. Prefer UUID lookups / GetItemsByTitle
  to detect and error on ambiguity the way fields already are. The 3/4 reference split also
  assumes vault/item names contain no slash.
- M3 - Hard-coded "add more" implicit-section id. GetSecretFromConnect treats a field
  as "no section" when field.Section == nil OR field.Section.ID == "add more". This
  depends on Connect emitting that exact literal. Centralize the implicit-section constants
  and cover with unit tests.
- M4 (partial) - Extract pure logic + unit tests. Pull out parseReference(ref) and
  matchFields(item, section, field) from GetSecretFromConnect and add table-driven tests
  (no section, "add more", duplicate labels, ID-vs-label matching, bad prefix, wrong part
  count). Ties into M3.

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
M4/M3 (extract parseReference/matchFields + table tests, name the "add more" constants),
then M2 (item/vault title disambiguation). The nits (N3, N4, N5) touch log output that
e2e.sh asserts on, so pair them with M4/M3 and update the assertions in the same commit.
