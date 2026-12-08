# Product Positioning: Truly Local-First Coding Agent

## Decision
Among the candidate differentiators (`truly local-first`, `session interop`, `review-first workflow`), `affer` commits exclusively to **truly local-first agentic engineering** on top of a single static `CGO_ENABLED=0` Go binary.

---

## Who It Is For
- Developers running **Ollama**, **`llama.cpp` (`llama-server`)**, or **`vLLM`** locally on workstations, laptops, or private LAN GPU nodes.
- Teams working inside air-gapped, regulated, or privacy-sensitive codebases who need **zero external network egress**, **zero hidden telemetry**, and **zero cloud-vendor runtime lock-in**.

---

## What `affer` Does That Claude Code & Codex CLI Do Not
1. **First-class local runtime probing (`internal/local`)**
   - Native inspection for **Ollama** (`/api/tags`, `POST /api/show`), **`llama.cpp`** (`GET /props`, `/v1/models`), and **`vLLM`** (`/v1/models` `max_model_len`).
   - Resolves live `ContextWindow` (`num_ctx` / `n_ctx` / `max_model_len`), `SupportsTools`, `SupportsThinking`, `SupportsVision`, parameter size, and quantization — instead of assuming every model has a 200k–1M cloud window and full vision/tool support.
2. **Hardware-aware capability profiles**
   - Curated local family profiles (`qwen2.5-coder`, `qwen3`, `deepseek-r1`, `deepseek-coder`, `llama3.x`, `gemma4`, `codestral`, `devstral`, `phi4`, `gpt-oss`) blended with live server capabilities.
   - Automatically scales repository-map token budget (`--map-budget`), max output tokens, and compaction thresholds to fit 8k–32k local KV-cache budgets cleanly.
3. **Hard zero-egress `--offline` / `"offline": true` mode**
   - Forces telemetry strictly off (`ModeOff`, `DisabledBy: "offline"`), rejecting remote telemetry flushes.
   - Blocks non-local HTTP egress across AI provider resolution, remote catalog refreshes, `affer upgrade`, and agent `fetch` / `web_search` tools — while allowing localhost and private-LAN inference endpoints (`localhost`, `127.0.0.1`, `[::1]`, RFC1918/`*.local`).
   - Combines with the OS command sandbox (`bwrap --unshare-net` / Landlock / `sandbox-exec` network deny) and 100% offline AST/lexical repo map (`internal/context/index`).
4. **Zero-dependency static binary**
   - Pure Go (`CGO_ENABLED=0`), embedded `modernc.org/sqlite`, zero Node/Python runtime requirements.

---

## What We Deliberately Did NOT Build
- **No embedded GGUF / CUDA / Metal inference runtime inside `affer`**: Embedding C/C++ inference bindings would break `CGO_ENABLED=0` cross-compilation and duplicate Ollama/`llama.cpp`/`vLLM`'s hardware backends.
- **No half-built external session importers or parallel cloud-sync workflow**: We rejected splitting effort across two differentiators. Existing SQLite sessions, checkpoints, `/diff`, `/fork`, and `/rewind` remain stable infrastructure supporting local-first development.
