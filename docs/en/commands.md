# Commands

> 全量命令表（每个子命令、每个 flag）在中文页：[../命令参考.md](../命令参考.md) —— 那是权威。
> 这一页给英文读者一条能走通的路：**27 条首屏命令 + 12 条第二屏命令**，`mnemo <cmd> --help` 永远更准。

## First screen (27)

| Command | What it does |
|---|---|
| `setup` | one-shot: detect sources → first index → write MCP config → `doctor` (idempotent) |
| `doctor` | health check: stale sources, index errors, broken cursors, library state (`--json` for agents) |
| `status` | one glance at the library and every source |
| `index` | incremental session index (built-in pi / claude / codex, extensible via `src`) |
| `maintain` | freshness: index + derived layers on demand (`inject` / `mcp` trigger it on their own) |
| `recall` | the everyday entry: candidates → weighted RRF → readable snippets |
| `reflect` | "why did we decide this": extractive summary + note / page / process evidence (zero model) |
| `mcp` | MCP stdio server, **one tool** named `mnemo` (`result` payload **632 B**, compact JSON) |
| `note` | explicit memory (short conclusions a human or model proposed): `add` / `ls` / `rm` / `edit` / `reindex` |
| `page` | page layer: an episode or theme aggregated from sessions |
| `sessions` | browse sessions: `ls` / `show`, plus `files` `trail` `blame` `fix` `how` `log` `brief` `ctx` `share` `recap` `resume` `handoff` `wip` `friction` `origin` `review` `stats` |
| `timeline` | what was decided and done in a time window, and which pages it clustered into |
| `doc` | document layer: `index` / `roots` / `find` / `ls` / `stats` / `rm` (separate entry, **off by default**) |
| `synth` | synthetic questions, offline: `rules` (templates) / `doc2query` (model) / `en` (English keywords) |
| `vector` | pro tier vector layer: session vectors from a local embedding service |
| `bench` | offline evaluation: build sets from history, then run recall on a frozen snapshot |
| `db` | library maintenance: backup / missing objects / dead tables / vacuum / backfill `project` |
| `config` | a full configuration snapshot in one call (for GUI / scripts) |
| `forget` | forget a session / note / document (soft by default, `--hard` also drops the text) |
| `redact` | scan (default) or redact (`--apply`) plaintext credentials already in the library |
| `restore` | restore a file the agent overwrote, taken from the edit payload (no file snapshot needed) |
| `sync` | cross-machine sync of the conclusion layer (notes / facts / pages / synth questions, not transcripts) |
| `ui` | local web UI (`http://127.0.0.1:18400/`) |
| `init` | create the library and register sources (idempotent, only directories that exist) |
| `version` | version and build info |
| `help` | help for any command |
| `completion` | shell completion script |

## Second screen (12)

These are subcommands, not top-level verbs: `mnemo --help` keeps the first screen short on purpose.

| Subcommand | What it does |
|---|---|
| `blob` | inline event bodies spilled past 2 KB (zstd), fetch them back |
| `inject` | the block an agent gets each turn: budgeted, ranked, never the raw transcript |
| `ingest` | feed hand-made NDJSON events (for tests / fake data, never real sessions) |
| `domain` | domain packs: `new` / `validate` / `use` (markers, kinds, needle templates, doc extensions) |
| `model` | the tier capability table: what can be called, in which tier, behind which flag |
| `feedback` | injection adoption funnel: which level dropped it, and why |
| `card` | session cards: zero-model summaries used by `orient` / `context` |
| `src` | sources: `add` / `check` / `ls` (a yaml per source, no code change to add a harness) |
| `deep` | deep cache: precompute frequent queries offline (`cache --min-hits 3`) |
| `fact` | fact layer with a double time axis: `build` / `ls --at 2026-03` / `show` / `rm` / `reindex` |
| `llm` | the two-stage model channel: `export` / `import` (batch, offline, zero cost at query time) |
| `export` | conclusion layer → markdown (`--md <dir>`, frontmatter included, read-only) |

## Global flags

`--root <dir>` (data directory, `$MNEMO_HOME`, default `~/.mnemo`) · `-v/--version` · `-h/--help`.

## What this page deliberately does not do

It does not translate the full flag tables — those live in [../命令参考.md](../命令参考.md) (Chinese) and in
`mnemo <command> --help`. Anything measured (hit@k, latency, byte budgets) is owned by
[../实测与基线.md](../实测与基线.md).