# Privacy

`affer` is a local coding agent. Your prompts, code, files, and credentials stay on your machine. The only network traffic affer initiates on its own is the anonymous usage telemetry described here; model traffic goes to whichever provider you configure.

## Default

Usage telemetry is **off by default**. Nothing is exported until you opt in:

```text
affer telemetry enable                  # persists to the global affer.json
AFFER_TELEMETRY=remote affer ...        # environment override for one process
```

When enabled in remote mode, events are sent to the project's hosted collector:

```
https://affer-telemetry-worker.affer.workers.dev/v1/events
```

A one-time notice is printed the first time affer runs with telemetry enabled. No notice is shown while telemetry is off.

## What is collected

Fields are allowlisted by the collector; anything not in this list is dropped.

| Field | Example | Purpose |
|---|---|---|
| `installId` | random UUID | distinct installs without identifying a person |
| `ts` | epoch ms | time-windowed aggregation; future-dated events rejected |
| `type` | `cli_command`, `provider_call`, `turn_usage`, `failure_signal`, `slash_command` | event class |
| `cliVersion`, `os`, `arch`, `terminal` | `0.5.0`, `windows`, `amd64`, `windows_terminal` | compatibility and platform splits |
| `command`, `slashCommand`, `surface` | `doctor`, `diff`, `tui` | feature adoption; names only, never arguments |
| `exitCode`, `durationMs`, `headless` | `0`, `412` | reliability and workflow friction |
| `provider`, `modelFamily`, `modelId` | `openrouter`, `claude`, `claude-sonnet-4-5` | provider reliability and latency |
| `httpStatus`, `errorKind`, `retryCount`, `latencyMs` | `429`, `rate_limit`, `1`, `810` | failure classification |
| `sessionKind`, `ephemeral`, `permissionMode`, `harnessVersion` | `tui`, `false`, `plan`, `hrn_ab12cd34ef56` | harness version reliability analysis |
| `inputTokens`, `outputTokens`, `cacheTokens`, `costUsd`, `rounds`, `toolCalls`, `toolErrors`, `turnStatus` | `1000`, `0.012` | cost and turn-shape analytics |
| `failureClass`, `tool`, `signature` | `tool_error`, `bash`, `exit code <n>` | aggregated failure taxonomy; signatures are sanitized |

Sanitization strips absolute paths, home directories, UUIDs, and key-shaped strings (for example `sk-…`, bearer tokens) from signatures before they are written locally or sent.

## What is never collected

- Prompt text, model responses, thinking/reasoning content
- Source code, file contents, diffs, or file names
- File system paths, repository names, branch names, remotes
- Usernames, hostnames, environment variable values
- API keys, tokens, cookies, or auth headers
- IP addresses — the edge worker uses the request IP only in memory for rate limiting and never writes it to storage

Telemetry is usage metadata, not content.

## Storage and retention

- Remote: PostgreSQL behind a Cloudflare Worker (Hyperdrive). A daily cron deletes rows older than **90 days**.
- The summary endpoint (`/v1/summary`) is bearer-token protected and not public.
- Local: events are always written to `<dataDir>/telemetry/events.jsonl` (and the anonymous install UUID to `<dataDir>/telemetry/install-id`). `affer telemetry clear` deletes the local event log; deleting the data directory resets the install UUID.

## Opting out

Any one of these disables collection and export:

```text
/telemetry off                          # TUI; persists to the global affer.json
affer telemetry disable --global        # CLI; same effect
AFFER_TELEMETRY=off affer ...           # environment override for one process
DO_NOT_TRACK=1 affer ...                # standard privacy env var
affer --no-telemetry ...                # single invocation
```

`/telemetry on`, `/telemetry local` (local JSONL only, no network export), and `affer telemetry enable` turn it back on.

Configuration is layered, but project `affer.json` files cannot change telemetry unless you explicitly trust them with `affer trust`. Until then the `telemetry` block of a project file is ignored, so a repository cannot enable export or redirect events to another endpoint.

## Self-hosting the collector

`telemetry-worker/` contains the full collector (Cloudflare Worker + Postgres schema + Hyperdrive config). Point the CLI at your own deployment:

```bash
affer telemetry enable --mode remote --endpoint https://<your-worker>.workers.dev/v1/events --global
```

or set `AFFER_TELEMETRY_ENDPOINT`. See [telemetry-worker/README.md](telemetry-worker/README.md).
