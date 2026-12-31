# opexec
a 1Password binary for OpenClaw SecretRef

## Background
When I created `opexec`, I couldn't find an OpenClaw plugin or utility that handled 1Password SecretRefs the way I expected while keeping my `openclaw.json` clean and neat. Everything I found forced you to set up a separate provider per secret because of how the 1Password CLI works. So I built my own single-binary provider in Go, and I still run it myself (I wrote the original version by hand and later used AI coding agents to harden edge cases and add test coverage).

`opexec` connects to 1Password via a **1Password Service Account**, a **1Password Connect Server**, or **both** (using Connect as primary with automatic fallback to the Service Account). It embeds the official Go SDKs directly, so you don't need the `op` CLI installed on your OpenClaw host.

### Requirements
* Go (`1.26.4` or newer; see https://go.dev/doc/install rather than older Linux distro packages)
* Git
* Paid 1Password account
* **At least one** of the following (or both for fallback):
  * A 1Password Service Account token with Read access to the target vault(s)
  * A 1Password Connect Server with an Access Token (can run in Docker on the same host as OpenClaw)
* *(Optional)* `jq`, if you want to run the `e2e.sh` end-to-end test script

## Download, Build, Install
### Assumptions
My OpenClaw gateway runs on Linux in user space. I'm assuming yours does too, so adapt paths below if your setup differs.

### Download and Build
1. Clone the repository and move into it:
   ```bash
   git clone https://github.com/bonafidejed/opexec.git
   cd opexec
   ```
1. *(Optional)* Run the unit tests to verify your Go toolchain:
   ```bash
   go test ./...
   ```
1. Create `~/.local/bin` if it doesn't exist, then build the binary:
   ```bash
   mkdir -p ~/.local/bin
   go build -o ~/.local/bin/opexec
   ```
   *(If you're building on macOS for a Linux host, you can cross-compile with `GOOS=linux GOARCH=amd64 go build -o opexec`—no CGO required—and copy the binary to `~/.local/bin/opexec` on the host.)*
1. Ensure the binary is executable so OpenClaw can run it:
   ```bash
   chmod 755 ~/.local/bin/opexec
   ```
1. Print and note the absolute path of the installed binary (`<your-absolute-path>` in the steps below, e.g. `/home/user/.local/bin/opexec`):
   ```bash
   realpath ~/.local/bin/opexec
   ```

### OpenClaw Environment Variable(s) for 1Password
To let `opexec` connect to 1Password, add your credentials as environment variables. If your OpenClaw gateway runs under systemd, put them in `~/.openclaw/gateway.systemd.env`. Otherwise, use `~/.openclaw/.env`.

If you're connecting to 1Password directly with a Service Account:
```
OP_SERVICE_ACCOUNT_TOKEN=<service-account-token>
```

If you're using a Connect Server (for example, running in Docker on the same host at `http://localhost:8080`):
```
OP_CONNECT_HOST=<connect-url-with-protocol-and-port>
OP_CONNECT_TOKEN=<api-key-token>
```

If you want to use a Connect Server as primary with Service Account fallback, include all three variables.

### OpenClaw Config
There are OpenClaw CLI tools for configuration and secrets, though I didn't master them—editing `openclaw.json` directly is straightforward. First, back up your config in `~/.openclaw`:
```bash
cp ~/.openclaw/openclaw.json ~/.openclaw/openclaw-backup.json
```

Add the `secrets.providers` block below to `openclaw.json`, substituting `<your-absolute-path>` from the previous step:
* **Service Account only:** `"passEnv": ["OP_SERVICE_ACCOUNT_TOKEN"]`
* **Connect Server only:** `"passEnv": ["OP_CONNECT_HOST", "OP_CONNECT_TOKEN"]`
* **Connect Server with Service Account fallback:** include all three in `"passEnv"`.

```json
... more JSON ...
  "secrets": {
    "providers": {
      "opexec": {
        "source": "exec",
        "command": "<your-absolute-path>",
        "timeoutMs": 10000,
        "passEnv": ["OP_SERVICE_ACCOUNT_TOKEN"],
        "jsonOnly": true
      }
    }
  }
... more JSON ...
```

**Keep `"timeoutMs": 10000` (or higher).** OpenClaw's exec `timeoutMs` defaults to **5000**, while `opexec`'s own `-timeout` flag (its overall retrieval deadline) defaults to `9s`. If you drop `timeoutMs`, OpenClaw will `SIGKILL` `opexec` after 5 seconds whenever 1Password is slow. If you raise `opexec`'s `-timeout`, keep `timeoutMs` above it so `opexec` finishes and logs a clear error to stderr before OpenClaw kills it.

Now you can reference secrets from that provider anywhere OpenClaw supports SecretRefs. (Not all OpenClaw config values are eligible for a SecretRef—see https://docs.openclaw.ai/reference/secretref-credential-surface.)

Update the target field in `openclaw.json` like this (the `"provider"` value must match the key name you picked under `secrets.providers`, e.g. `"opexec"`):
```json
... more JSON ...
"apiKey": { "source": "exec", "provider": "opexec", "id": "op://Vault/Item/field" }
... more JSON ...
```

See below for how 1Password references work, and see [Command Line Testing](#command-line-testing) if you want to verify `opexec` directly from a shell before restarting the gateway.

Once your environment variables and `openclaw.json` are updated, restart your gateway:
```bash
openclaw gateway restart
```

## Appendix
### How opexec works
The `"id"` configured in `openclaw.json` is a 1Password Reference to a vault, item, (optional) section, and field. You're responsible for granting your Service Account or Connect Server Access Token read access to the right vault(s). I actually recommend running a Connect Server—it takes a single Docker Compose file and a JSON credentials file, and you can be up and running on `http://localhost:8080` in minutes (see https://www.1password.dev/connect and click **Get Started**).

`opexec` reads its credentials from environment variables (the same ones used by the 1Password CLI; they cannot be passed as CLI flags):
* `OP_SERVICE_ACCOUNT_TOKEN` alone: connects directly to 1Password.
* `OP_CONNECT_HOST` and `OP_CONNECT_TOKEN`: connects to your Connect Server.
* All three set: tries Connect first (capped at 3/5 of `-timeout` so the fallback isn't starved) and falls back to the Service Account when Connect is unreachable, returns `401`/`403`/`5xx`, times out, or can't find a missing/unscoped item (`404` / not-found / field mismatch). Partial fallbacks only retry the unresolved IDs; duplicate-title ambiguity and malformed references never fall back.

CLI flags:
* `-timeout` (default `9s`): overall deadline for secret retrieval (keep below OpenClaw's `timeoutMs`).
* `-file`: in addition to always logging to `stderr`, writes logs to `opexec.log` (`0600` permissions) in the current working directory.

1Password references use the format `op://<Vault>/<Item>/[<Section>/]<FieldLabelOrID>`. You can get the exact reference in the 1Password desktop UI by right-clicking a field and choosing **Copy Secret Reference**.
* **Sections matter:** An unsectioned 3-part reference (`op://Vault/Item/field`) only matches unsectioned fields, and a 4-part reference (`op://Vault/Item/Section/field`) only matches inside that section. Copying from the 1Password UI is safer than writing references by hand. Empty path segments (like `op://Vault/Item//field`) are rejected.
* **Collisions / duplicates:** If two fields in the same section share a label, `op://Vault/Item/MyField` will error as `AMBIGUOUS_DUPLICATE_KEY`—refer to those fields by their field ID instead (e.g., `op://Vault/Item/ahwueiposjkl23hjkw7832jlre`). The same applies if two vaults or two items share a title: use their 26-character 1Password IDs instead of titles.

### A Bit about the OpenClaw SecretRef
`opexec` reads an OpenClaw exec request JSON from `stdin` and writes a JSON response to `stdout` per the SecretRef contract (https://docs.openclaw.ai/gateway/secrets#secretref-contract). Sample payloads are included in `payloads/example_request_payload.json` and `payloads/example_response_payload.json`.
* **Strict envelope:** Only `protocolVersion: 1` is accepted, unknown JSON fields are rejected, and requests with no IDs (or blank IDs) fail before touching credentials or the network.
* **Per-ID errors vs. process failure:** A reference that cannot be resolved does not fail the whole batch—the response returns healthy IDs in `values` and maps failed IDs in `errors` to a contract wire code (`NOT_FOUND`, `AMBIGUOUS_DUPLICATE_KEY`, or opaque `INVALID_REFERENCE` / `PROVIDER_ERROR` for failures OpenClaw has no UI presentation for). Only envelope errors or backend-level failures (unreachable backend, bad credentials, blown deadline with no resolved values) exit nonzero with no JSON. Only `code` goes on the wire to avoid leaking secret details; full diagnostics go to `stderr` (and `opexec.log` with `-file`).
* Not all OpenClaw configuration values are eligible for a SecretRef—see https://docs.openclaw.ai/reference/secretref-credential-surface.

### Working on `opexec` (Notes for Contributors)
* **Layout & history:** All Go code lives in a single `main` package across `opexec.go` and `opexec_test.go`. See `TODO.md` for the review history and design decisions (including why bounded parallel resolution `N6` was rejected).
* **Connect SDK quirks:** `connect-sdk-go` has no `context.Context` support and uses `http.DefaultClient` with no timeout, so blocking calls are wrapped in `callWithDeadline`. Its `GetItem` helper also guesses between titles and UUIDs and masks duplicates, so `opexec` explicitly uses `resolveVaultID` / `resolveItem` (matching 26-character lowercase alphanumeric IDs `^[a-z0-9]{26}$`) so duplicate titles surface as `AMBIGUOUS_DUPLICATE_KEY` instead of falling back.
* **Unsectioned fields quirk:** 1Password Connect places unsectioned fields under either a `nil` section or a synthetic section with ID `"add more"` (`implicitSectionID`), which `findMatchingField` handles explicitly.
* **Service Account SDK quirks:** `onepassword-sdk-go` embeds a pure-Go Wazero/Extism WASM runtime (which is why the binary is ~30 MB and needs no `op` CLI) and returns untyped error strings from `Resolve`. `classifySAError` matches observed phrasing (`"no item matched"`, `"cannot be found"`, `"more than one ... matched"`), and the live `-missing` / `-dup-field` E2E modes catch upstream wording drift.
* **Unit tests:** Run `go test -v ./...` for fast offline tests using `net/http/httptest` stubs (no 1Password credentials required). Set `OP_EXEC_TEST_OP=1` to include `TestGetSecretFromOP_ContextCancelled` (which initializes the WASM core).

### Payloads for Development and Testing
Copy `payloads/example_request_payload.json` to `payloads/payload.json` (gitignored) and replace the `"ids"` entries with valid 1Password references from your own vault:
```json
{ "protocolVersion": 1, "provider": "opexec", "ids": ["op://Vault/OpenAI/credential","op://Vault/Telegram/token","op://Vault/Slack/userToken"] }
```

### Visual Studio Code
I developed this on my Mac with Visual Studio Code. Below is an example `.vscode/launch.json` (`.vscode/` is gitignored) to start from—insert your Service Account token, your two Connect Server variables, or all three:
```json
{
    "version": "0.2.0",
    "configurations": [
        {
            "name": "Launch Package",
            "type": "go",
            "request": "launch",
            "mode": "auto",
            "program": "opexec.go",
            "stdinFrom": "${workspaceFolder}/payloads/payload.json",
            "env": {
                "OP_SERVICE_ACCOUNT_TOKEN": "<your_token_here>"
            }
        }
    ]
}
```

### Command Line Testing
Export your 1Password environment variable(s) for the current shell session (for example, from your OpenClaw env file):
```bash
set -a; source ~/.openclaw/gateway.systemd.env; set +a
```

Build the local binary in the repo root and pipe your test payload to it:
```bash
go build
cat payloads/payload.json | ./opexec
```

### End-to-End Test Suite
`e2e.sh` rebuilds `./opexec` and runs it against real 1Password with isolated environments per mode, asserting on both the JSON response and the routing logs. It requires `jq` and reads credentials from a gitignored `.env` file in the repo root (`OP_CONNECT_HOST`, `OP_CONNECT_TOKEN`, `OP_SERVICE_ACCOUNT_TOKEN`).

Core modes (only need `.env` and `payloads/payload.json`):
```bash
./e2e.sh -connect            # Connect serves
./e2e.sh -serviceaccount     # Service Account serves
./e2e.sh -connect-fallback   # dead Connect host, Service Account rescues
```

Live fixture modes additionally exercise duplicate titles, sections,
ambiguous fields, and not-found references. They need the throwaway items
in `FIXTURES.md` and a local `e2e.config.json` (copy
`e2e.config.sample.json`). Anything missing is reported as `SKIP` instead
of failing, so a fresh fork stays green until you set fixtures up; add
`-strict` to make skips fail in CI.
```bash
./e2e.sh -fixtures           # exact values, both backends must agree
./e2e.sh -dupe               # duplicate item titles -> per-id AMBIGUOUS_DUPLICATE_KEY, no fallback
./e2e.sh -dup-field          # duplicate field labels fall through to the official resolver
./e2e.sh -missing            # not-found falls back, then reports per-id NOT_FOUND
./e2e.sh -partial            # one good + one missing id: values and errors coexist
```
