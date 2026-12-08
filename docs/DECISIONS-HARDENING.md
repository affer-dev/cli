# Architecture & Dependency Decisions — Hardening Pass

This document records dependency and build-architecture decisions for the hardening pass.

---

## Dependency Budget Policy

Starting baseline (`go.mod`): **6 direct dependencies** (`github.com/bmatcuk/doublestar/v4`, `github.com/charmbracelet/bubbletea`, `github.com/charmbracelet/lipgloss`, `github.com/google/uuid`, `golang.org/x/sys`, `modernc.org/sqlite`) with `CGO_ENABLED=0` required across `windows/amd64`, `linux/*`, and `darwin/*`.

**Result after all workstreams: still 6 direct dependencies (0 added).**

---

## Workstream 1 — Linux Fallback (`Landlock`) via `golang.org/x/sys/unix`

- **Choice:** Invoke `bubblewrap` (`bwrap`) out-of-process when available and fall back to Linux kernel **Landlock** using `golang.org/x/sys/unix` raw syscall wrappers (`SYS_LANDLOCK_CREATE_RULESET`, `SYS_LANDLOCK_ADD_RULE`, `SYS_LANDLOCK_RESTRICT_SELF`, `LANDLOCK_RULE_PATH_BENEATH`, `PR_SET_NO_NEW_PRIVS`) inside an explicit re-exec child trampoline (`affer __sandbox-landlock`).
- **Rejected alternative:** Adding `github.com/landlock-lsm/go-landlock` or C-based `libseccomp` bindings.
- **Justification:** `golang.org/x/sys` is already in `go.mod`, requires zero C compiler (`CGO_ENABLED=0` intact), adds 0 new external dependencies, and lets us enforce exact kernel ABI size compatibility (`8` bytes for ABI v1–v3, `16` bytes for ABI v4+ TCP net rules) without extra third-party code.

---

## Workstream 2 — Multi-Language Repo Map under `CGO_ENABLED=0`

- **Choice:**
  - **Go (`.go`):** Go stdlib `go/parser`, `go/ast`, and `go/token`.
  - **TypeScript / JavaScript (`.ts`, `.tsx`, `.js`, `.jsx`, `.mjs`, `.cjs`), Python (`.py`), and Rust (`.rs`):** Documented lightweight deterministic lexical extractors (comment/string stripping, declaration & import scanners, and identifier tokenization for cross-file reference edges).
- **Rejected alternative:** Adding `github.com/tetratelabs/wazero` + Tree-sitter C grammars compiled to WebAssembly (`tree-sitter.wasm` + per-language `.wasm` embedded assets).
  - *What `wazero` would do:* Provide a pure-Go WebAssembly runtime executing Tree-sitter CST parsers without CGO.
  - *Why rejected here:*
    1. **Binary size cost:** `wazero` adds ~2.5–4 MB of Wasm runtime code plus ~1–3 MB per embedded language `.wasm` grammar (~6–15 MB static binary bloat across TS/JS/Python/Rust), noticeably increasing download & npm release tarball sizes.
    2. **Cold-start latency & complexity:** Compiling Wasm modules on first index build adds measurable startup overhead compared to a single-pass Go lexical scanner (<1ms per file).
    3. **Marginal accuracy gain for repo maps:** A token-budgeted structural repo map (`"path — top symbols — one-line role"` + import/reference PageRank) only requires top-level definitions (`func`/`class`/`type`/`struct`/`trait`/`const`), import edges, one-line doc roles, and identifier tokens — not full expression-level CST rewriting. Stdlib `go/parser` + deterministic per-language scanners meet this with **0 added dependencies**, **0 binary bloat**, and full **`CGO_ENABLED=0`** portability.
    4. **Reversibility:** Extraction sits behind clean `extractGo` / `extractLang` helpers in `internal/context/index`, so individual language extractors can be upgraded independently later if needed.
