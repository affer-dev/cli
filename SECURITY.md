# Security Policy

## Reporting a vulnerability

Please do **not** open a public issue for a security vulnerability.

Report vulnerabilities privately through GitHub Security Advisories for this repository:
<https://github.com/affer-dev/affer-cli/security/advisories/new>

Include:

- affected version and platform;
- exact reproduction steps or proof of concept;
- impact and attacker model;
- relevant configuration (for example MCP servers, permission mode, hooks, or server settings).

We will acknowledge reports as soon as practical, investigate, and coordinate a fix and disclosure timeline with the reporter.

## Scope

Security-sensitive areas include:

- workspace file access and patch/write/edit safeguards;
- OS-level command execution sandbox (`internal/sandbox`), permission modes, hooks, MCP servers, and LSP servers;
- secret storage and environment-variable inheritance;
- prompt attachments and path traversal;
- the local HTTP server and bearer-token handling;
- telemetry privacy and path redaction;
- npm binary installation and upgrade/release integrity.

## OS Command Execution Sandbox

Shell commands spawned by `internal/tools` pass through `internal/sandbox`, controlled by `--sandbox=<mode>` (`read-only`, `workspace-write`, `danger-full-access`) or `"sandbox"` in `affer.json` (default: `workspace-write`). Untrusted project `affer.json` `"sandbox"` blocks are stripped until `affer trust` is run.

- **Linux:** Uses `bubblewrap` (`bwrap`) with `--ro-bind / /`, workspace `--bind` (only in `workspace-write`), `--tmpfs /tmp`, `--proc /proc`, `--dev /dev`, `--die-with-parent`, `--new-session`, and `--unshare-net` unless `allowNetwork` is true. When `bwrap` is absent or user namespaces are restricted, `affer` falls back to Linux kernel **Landlock** (`golang.org/x/sys/unix`) for filesystem write confinement (and TCP confinement on Landlock ABI v4+ / Linux >= 6.7). If neither mechanism is available, non-`danger-full-access` commands **fail closed** rather than silently running unsandboxed.
- **macOS:** Generates a Seatbelt SBPL profile (`(deny default)`) executed via `sandbox-exec` (deprecated upstream by Apple, still functional on macOS) allowing read access, restricting writes strictly to the workspace, `/tmp`, caches, and `extraWritable` roots (only in `workspace-write`), and denying network unless `allowNetwork` is enabled.
- **Windows (known gap):** Windows currently has **no OS-level command sandbox**. Commands run with the invoking user's filesystem and network privileges, and `affer` prints a one-line warning and logs an event on first command preparation. On Windows, rely on interactive confirmation (`default` / `plan` permission modes) and avoid auto-approving untrusted shell commands.

## Operational recommendations

- Do not run untrusted projects in `bypassPermissions` mode.
- Review project `affer.json` files before trusting them; trusted project configuration can define commands, hooks, MCP servers, and LSP servers.
- Keep permission rules restrictive for networked or destructive shell commands.
- Store provider keys in the OS/user config rather than committing them to a repository.
- Treat MCP and LSP servers as executable code supply-chain dependencies.
- Bind `affer serve` only to localhost unless you understand the exposure. Its token is stored with owner-only permissions, but network exposure still increases risk.

## Supported versions

Security fixes are applied to the latest released version. Older releases may not receive backports while the project is pre-1.0.
