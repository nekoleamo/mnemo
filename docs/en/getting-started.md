# Getting started

> 中文完整教程（含每步真实输出、排障、备份迁移、忘掉与脱敏）：[../教程.md](../教程.md)。
> 这一页只到"第一次查得到"为止。

## 1. Install

```bash
# macOS / Linux
curl -fsSL https://raw.githubusercontent.com/nekoleamo/mnemo/main/scripts/install.sh | sh
# Windows
iwr -useb https://raw.githubusercontent.com/nekoleamo/mnemo/main/scripts/install.ps1 | iex
# or: brew install nekoleamo/mnemo/mnemo  ·  scoop bucket add mnemo https://github.com/nekoleamo/scoop-mnemo && scoop install mnemo
```

Both scripts do the same four things: detect the platform → download the archive → **verify `SHA256SUMS`**
→ install into `PATH` (`/usr/local/bin`, falling back to `~/.local/bin`). `--version vX.Y.Z` /
`--prefix <dir>` are optional; `MNEMO_BASE` overrides the mirror.

## 2. Set up

```bash
mnemo setup      # detect harnesses → register sources → first index → write MCP config → doctor
mnemo doctor     # exit 0 when green; --json for agents
```

`setup` detects `~/.pi/agent/sessions`, `~/.claude/projects`, `$CODEX_HOME/sessions`, registers what it
finds, runs the first index, then writes `mnemo` idempotently into every harness config it can see
(JSON for pi / Claude Code / Gemini CLI, TOML for Codex CLI; the previous file is backed up first).

## 3. What it wrote

```json
{ "mcpServers": { "mnemo": { "command": "/Users/you/.local/bin/mnemo", "args": ["mcp"] } } }
```

That is the whole integration: **one tool, one name**, so it does not eat the agent's context budget —
the entire `tools/list` `result` payload is **632 B**.

## 4. First queries

```bash
mnemo recall "怎么配向量超时"            # the everyday entry: ranked sessions + a readable snippet
mnemo reflect "当初为什么把文档层做成独立入口"   # "why did we decide this": notes → pages → process
mnemo sessions fix "构建脚本总失败"       # cluster by error fingerprint, then jump to the fix
mnemo doc find "哪份文档写过 SHA256 校验"   # the document layer (a separate entry, off by default)
```

From an agent you do not type these: the MCP tool exposes `mode=recall|context|fix|orient|blame|reflect|
status|remember` plus one `deep` flag. `mode=remember` only writes a **`pending`** note — a human has to
accept it before it can be recalled.

## 5. Where to go next

- every command: [commands.md](commands.md) and `mnemo <command> --help`
- install / upgrade / rollback in depth: [../教程.md](../教程.md) §0 与 §12.1（Chinese）
- why two tiers, and what pro adds: [../架构-档位边界.md](../架构-档位边界.md)（Chinese）
- **numbers and their caveats**: [../实测与基线.md](../实测与基线.md)（Chinese）