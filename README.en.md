# mnemo

[![ci](https://github.com/nekoleamo/mnemo/actions/workflows/ci.yml/badge.svg)](https://github.com/nekoleamo/mnemo/actions/workflows/ci.yml)

**A local-first memory layer for coding agents.** Index pi / Claude Code / Codex / any NDJSON harness
session logs into one SQLite file, then recall "did I ask this before", "why did we decide this",
"who changed this line" through **one MCP tool** — no network, no daemon, one file you can delete.
Website: [nekoleamo.github.io/mnemo](https://nekoleamo.github.io/mnemo/) (built from `site/`, static, zero external assets) · 中文：[README.md](README.md)

| Red line | Measured |
|---|---|
| **No model at runtime** (base tier) | recall is one SQLite query; only the pro tier adds one embedding call (local 0.6B or any OpenAI-compatible endpoint) |
| Binary **≤20 MiB**, heap **≤96 MiB** | 17.8 MiB (darwin/arm64) · 19.2 MiB (darwin/amd64, 795 KiB headroom); heap pinned by `debug.SetMemoryLimit` |
| Recall **p95 ≤130 ms** | base 101 / pro 118 ms (needles-950, n=688, at a 1-min load of 0.5/core) |

Headline numbers: the whole `tools/list` **`result` payload** is **632 B** (compact JSON, eight `mode`s + one
`deep` flag); binaries are **17.8 / 19.2 MiB** (pure Go, no cgo, 6 direct dependencies); recall p95 is
**101 / 118 ms**, p50 30 / 33 ms. Latency only compares at the same load — see [docs/实测与基线.md](docs/实测与基线.md).

## Install

| Channel | Command |
|---|---|
| curl (macOS / Linux) | `curl -fsSL https://raw.githubusercontent.com/nekoleamo/mnemo/main/scripts/install.sh \| sh` |
| iwr (Windows) | `iwr -useb https://raw.githubusercontent.com/nekoleamo/mnemo/main/scripts/install.ps1 \| iex` |
| Homebrew | `brew install nekoleamo/mnemo/mnemo` |
| Scoop | `scoop bucket add mnemo https://github.com/nekoleamo/scoop-mnemo` then `scoop install mnemo` |

```bash
mnemo setup && mnemo doctor     # detect harnesses → register sources → first index → write MCP config → doctor
```

`setup` detects `~/.pi/agent/sessions`, `~/.claude/projects`, `$CODEX_HOME/sessions` and writes
`{ "mcpServers": { "mnemo": { "command": "/Users/you/.local/bin/mnemo", "args": ["mcp"] } } }` idempotently into every
harness config it finds (JSON for pi / Claude Code / Gemini CLI, TOML for Codex CLI). `setup` writes the
**expanded** absolute path: harnesses spawn MCP servers without a shell, so a literal `~` will not resolve.

## Docs

English: [getting-started](docs/en/getting-started.md) · [commands](docs/en/commands.md) (27 first-screen +
12 second-screen) · [which deep dive for what](docs/en/README.md). Deep dives stay **Chinese-only**
(measured on a Chinese coding-agent corpus): [教程](docs/教程.md) · [实测与基线](docs/实测与基线.md) ·
[设计取舍](docs/设计取舍.md) · [命令参考](docs/命令参考.md).

## Development

`go test ./...` (all green, ≈60 s) · `go vet ./... && staticcheck ./... && gofmt -l .` ·
`bash scripts/package.sh v0.2.0` (tar.gz + zip + SHA256SUMS → `dist/`, fails above 20 MiB).
Read [CONTRIBUTING.md](CONTRIBUTING.md) first; before touching recall see
[docs/方法-评测与调参.md](docs/方法-评测与调参.md) §3 (what already proved not to work).

Apache-2.0 · [LICENSE](LICENSE)
