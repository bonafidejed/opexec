# Live e2e fixtures

The `-fixtures`, `-dupe`, `-dup-field`, `-missing`, and `-partial` modes of `e2e.sh`
exercise tricky reference shapes (duplicate titles, sections, ambiguous
fields, missing items) against **real** 1Password. They need a few
throwaway items and one config file. Until those exist, those modes
report `SKIP` and the suite stays green.

## 1. Create the fixture items

Create these in **one vault** (in this repo the vault is `Kai`). Use the
1Password desktop app or web vault editor. The names and values are exact:
`e2e.sh` asserts on them, and one of them (the canary) deliberately guards
against accidentally pointing the suite at a real item.

### Item 1 and Item 2: `opexec-dupe` (create TWICE, identical title)

Two separate items, both titled exactly `opexec-dupe`:

| Item | Field (unsectioned) | Value |
|---|---|---|
| first `opexec-dupe`  | `token` | `fixture-one` |
| second `opexec-dupe` | `token` | `fixture-two` |

These exist so `op://<vault>/opexec-dupe/token` is genuinely ambiguous.
The suite asserts opexec reports the id as `AMBIGUOUS_DUPLICATE_KEY`
instead of silently picking one (and never consults the fallback).

### Item 3: `opexec-fields` (one item)

| Section | Field | Value |
|---|---|---|
| (none) | `username` | `outside` |
| `Login` | `username` | `inside` |
| (none) | `dup` | `dup-a` |
| (none) | `dup` | `dup-b` |
| (none) | `marker` | `opexec-fixture-v1` |

Why this shape:
- `username` exists both unsectioned and inside section `Login`, so
  `op://<vault>/opexec-fields/username` (3-part) must return `outside`
  and `op://<vault>/opexec-fields/Login/username` (4-part) must return
  `inside`. This proves sectioned fields are excluded from unsectioned
  matching (the `"add more"` quirk) on both backends.
- `dup` appears twice unsectioned: opexec's own matcher must call this
  ambiguous and fall through to the Service Account resolver, whose
  behavior the `-dup-field` mode pins.
- `marker` is a canary: its exact value proves the configured item really
  is the fixture and not a same-named real item.

### Never create this name

`opexec-no-such-item` must never exist in the vault; the `-missing` and
`-partial` modes reference it to prove not-found falls back and then
reports a per-id `NOT_FOUND`.

## 2. Configure your run

Copy `e2e.config.sample.json` to `e2e.config.json` (gitignored) and adjust:

```json
{
  "vault": "Kai",
  "fixtures": {
    "simple_item": "Radarr",
    "simple_field": "hostname",
    "dupe_item": "opexec-dupe",
    "section_item": "opexec-fields"
  },
  "expected": {
    "plain": "outside",
    "sectioned": "inside",
    "canary": "opexec-fixture-v1"
  }
}
```

- `vault` — the vault holding the fixture items. **Your Connect token in
  `.env` must be scoped to this vault**, or Connect-mode cases cannot see
  them (1Password Connect tokens are scoped per vault).
- `fixtures.simple_item` / `simple_field` — optional; any real,
  uniquely-named item you are comfortable printing the value of (e2e
  prints responses). Its case only asserts presence, never the value.
- `fixtures.dupe_item` / `section_item` — the titles from step 1.
- `expected.*` — override only if you deliberately chose different fixture
  values; defaults match the tables above.

## 3. Run

```bash
./e2e.sh -fixtures      # exact values, 3-part + 4-part refs, both backends agree
./e2e.sh -dupe          # duplicate item titles -> per-id AMBIGUOUS_DUPLICATE_KEY, never falls back
./e2e.sh -dup-field     # duplicate field labels fall back to the official resolver
./e2e.sh -missing       # not-found falls back, then reports per-id NOT_FOUND
./e2e.sh -partial       # one good + one missing id: values and errors coexist
```

The core modes (`-connect`, `-serviceaccount`, `-connect-fallback`) read
`payloads/payload.json` (local, gitignored). Prefer **fixture references**
there instead of real secrets — e2e prints responses, and `opexec.log`
records the reference names. A good default:

```json
{"protocolVersion":1,"provider":"opexec","ids":["op://<vault>/opexec-fields/marker","op://<vault>/opexec-fields/username","op://<vault>/opexec-fields/Login/username"]}
```

Missing credentials, config file, or config slots cause `SKIP` (exit 0)
with a pointer here; add `-strict` to turn skips into failures for CI.
