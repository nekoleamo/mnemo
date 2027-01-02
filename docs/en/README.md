# Docs — English entry

> **Deep dives stay Chinese-only.** They are measured on a Chinese coding-agent corpus, and translating
> measurement notes is how numbers quietly drift apart. This page is the English map: what to read, in
> what order, and where to stop. The Chinese map (same structure, full doc set) is [../README.md](../README.md).

## First run (English)

| # | Doc | What you get |
|---|---|---|
| 1 | [../../README.en.md](../../README.en.md) | what it is, three red lines, three numbers, install |
| 2 | [getting-started.md](getting-started.md) | install → `setup` → first query, with the exact JSON it writes |
| 3 | [commands.md](commands.md) | command surface: 27 first-screen + 12 second-screen commands |
| 4 | [../agent-自动配置.md](../agent-自动配置.md) | hands-off config for agents / CI (Chinese: decision tree, idempotent sequence, JSON exits, failure table) |
| 5 | [../适配矩阵.md](../适配矩阵.md) | harness matrix: session formats, compaction shapes, collectability, inject channels (Chinese) |

## Tuning recall (Chinese-only)

| Doc | Why read it |
|---|---|
| [../方法-评测与调参.md](../方法-评测与调参.md) | how to build your own eval sets, the discipline, **directions already proven not to work** |
| [../实测与基线.md](../实测与基线.md) | **the single source of numbers**: two tiers × nine sets, latency, injection, external benchmarks |
| [../通用算法.md](../通用算法.md) | each processing stage as an algorithm (input / output / parameters / generalization point) |
| [../架构-档位边界.md](../架构-档位边界.md) | why the base/pro boundary is a code table, not a convention |
| [../设计取舍.md](../设计取舍.md) | what we decided, why, and what we explicitly do **not** do |

## Operations

Install / upgrade / rollback: [../../README.en.md](../../README.en.md) + [../教程.md](../教程.md) §12.1 ·
env vars: [../环境变量.md](../环境变量.md) · backup / forget / redaction / troubleshooting:
[../教程.md](../教程.md) §11~§13 · every command: `mnemo <command> --help` is the authority.

## Numbers

Every number in the English pages is the same string as in the Chinese page (**`result` payload 632 B**,
binaries **18.1 / 19.6 MiB**, recall p95 **101 / 118 ms**). If they ever disagree, the baseline page wins —
[../实测与基线.md](../实测与基线.md).