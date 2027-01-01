# mnemo

[![ci](https://github.com/nekoleamo/mnemo/actions/workflows/ci.yml/badge.svg)](https://github.com/nekoleamo/mnemo/actions/workflows/ci.yml)

**本地优先的 agent 记忆层。** 把 pi / Claude Code / Codex / 任何 NDJSON harness 的会话记录索引进一个
SQLite 文件，之后只用**一个 MCP 工具**，就能把「我以前是不是问过这个」「当初为什么这么定」「这行代码是谁改的」找回来 —— 不联网不常驻，库就是一个文件，能删也能备份。
官网与特性演示：[nekoleamo.github.io/mnemo](https://nekoleamo.github.io/mnemo/)（站点由 `site/` 生成，纯静态、零外部资源）· English: [README.en.md](README.en.md)

三条红线，所有取舍都在这三条之内：

| 红线 | 实测（口径见下） |
|---|---|
| 运行时**不调模型**（base 档） | 召回就是一次 SQLite 查询；pro 档才多一层 embedding（本机 0.6B 或任意 OpenAI 兼容端点） |
| 二进制 **≤20 MiB**、堆 **≤96 MiB** | 18.1 MiB（darwin/arm64）· 19.5 MiB（darwin/amd64，距门禁 484 KiB）；堆由 `debug.SetMemoryLimit` 钉住 |
| 召回 **p95 ≤130 ms** | base 101 / pro 118 ms（needles-950，n=688，@ 1 分钟负载 0.5/核） |

## 三个数字

- **632 B** —— MCP `tools/list` 的 `result` 载荷（compact JSON，八个 `mode` + 一个 `deep` 开关），不占 agent 上下文预算；写回只有 `mode=remember` 一条路，落成 `pending` 笔记，人 `accept` 后才进召回。
- **18.1 / 19.5 MiB** —— darwin arm64 / amd64 的发布二进制（`-trimpath -ldflags="-s -w"`，纯 Go、无 cgo，直接依赖 6 个）。
- **101 / 118 ms** —— 召回 p95（base / pro），同一份快照、同一批 688 条 needle，p50 30 / 33 ms；负载口径与每次读数见 [docs/实测与基线.md](docs/实测与基线.md)。

## 安装

| 方式 | 命令 |
|---|---|
| curl（macOS / Linux） | `curl -fsSL https://raw.githubusercontent.com/nekoleamo/mnemo/main/scripts/install.sh \| sh` |
| iwr（Windows） | `iwr -useb https://raw.githubusercontent.com/nekoleamo/mnemo/main/scripts/install.ps1 \| iex` |
| Homebrew | `brew install nekoleamo/mnemo/mnemo` |
| Scoop | `scoop bucket add mnemo https://github.com/nekoleamo/scoop-mnemo` 然后 `scoop install mnemo` |
| 手动（离线） | 下 `mnemo_<版本>_<os>_<arch>.tar.gz` → `shasum -a 256 -c SHA256SUMS` → 取里面的二进制 |
| 源码 | `go build -trimpath -tags nofips -ldflags="-s -w" -o ./bin/mnemo ./cmd/mnemo` |

两个脚本干的是同一件事：认平台 → 下产物 → **校验 SHA256** → 装进 PATH。可选 `--version vX.Y.Z` / `--prefix <目录>`；逐项细节（含装不进 `/usr/local/bin` 的退化路径）见 [docs/教程.md](docs/教程.md) §0。

**国内下载慢就用镜像**（GitHub 仍是事实源，Gitee 是同字节的另一份，哈希两边通用）：

```bash
curl -fsSL https://gitee.com/null_593_5354/mnemo/raw/main/scripts/install.sh | sh -s -- --mirror gitee
iwr -useb https://gitee.com/null_593_5354/mnemo/raw/main/scripts/install.ps1 | iex   # Windows
brew tap null_593_5354/mnemo https://gitee.com/null_593_5354/homebrew-mnemo.git && brew install null_593_5354/mnemo/mnemo
scoop bucket add mnemo https://gitee.com/null_593_5354/scoop-mnemo && scoop install mnemo
```

## 接进 agent

```bash
mnemo setup      # 探测 harness → 登记源 → 首索引 → 写 MCP 配置 → 体检（幂等，可反复跑）
mnemo doctor     # 全绿 exit 0；--json 给 agent 读
```

`setup` 会探测 `~/.pi/agent/sessions`、`~/.claude/projects`、`$CODEX_HOME/sessions`，再把 `mnemo` 幂等地写进已装 harness 的配置（pi / Claude Code / Gemini CLI 的 JSON、Codex CLI 的 TOML，改前备份），核心就是一段 `{ "mcpServers": { "mnemo": { "command": "/Users/you/.local/bin/mnemo", "args": ["mcp"] } } }`（`setup` 写的是展开后的绝对路径：harness 起进程不经过 shell，`~` 会被当成普通字符，照抄 `~/.local/bin/mnemo` 会找不到可执行文件）。

要 agent 自己配：把 [docs/agent-自动配置.md](docs/agent-自动配置.md) 丢给它（决策树、幂等命令序列、
`--json` 出口、故障表、禁区）。

## 文档地图

| 文档 | 读它解决什么 |
|---|---|
| [docs/命令参考.md](docs/命令参考.md) | 全量命令表（首屏 27 条 + 第二屏 12 条）、子命令与常用 flag |
| [docs/教程.md](docs/教程.md) | 从零到接入的完整流程：每步真实输出、排障、备份迁移、忘掉与脱敏 |
| [docs/方法-评测与调参.md](docs/方法-评测与调参.md) | 怎么造集（真值唯一法）、评测纪律、**已验证无效的方向**（别重开） |
| [docs/实测与基线.md](docs/实测与基线.md) | **数字口径的唯一出处**：在册集两档基线、延迟/注入/外部基准、有数字支撑的负结果（默认关 = 该分支不执行，不声称无回归，逐格差异见 12-27 段） |
| [docs/设计取舍.md](docs/设计取舍.md) | 为什么长这样：写路径四种结局 / 双时间轴 / 文档层独立入口 / **明确不做**清单 |
| [docs/架构-档位边界.md](docs/架构-档位边界.md) | base / pro 能力表的由来与守卫（哪些实测不该开） |
| [docs/通用算法.md](docs/通用算法.md) | 数据流与每个处理环节的算法、本地假设审计表 |
| [docs/环境变量.md](docs/环境变量.md) | 全部 `MNEMO_*` 键（含排序旋钮注册表与运维覆盖） |
| [docs/README.md](docs/README.md) | 按「你想解决什么」组织的文档索引 |

## 开发

```bash
go test ./...                        # 全包全绿（全量约 60 s）
go vet ./... && staticcheck ./... && gofmt -l .
bash scripts/package.sh v0.2.0       # 五平台 tar.gz + Windows zip + SHA256SUMS → dist/（超 20 MiB 会 fail）
```

- 新增召回通道前先读 [docs/方法-评测与调参.md](docs/方法-评测与调参.md) §三；改权重或阈值要写清「先验 + 校准流程」
- 改行为要跑全量评测集 + `bench inject --save` + `bench verify`，**两档各跑一遍** —— 口径没变才算没变
- 提交前的三条命令、目录约定、不分发哪三样：见 [CONTRIBUTING.md](CONTRIBUTING.md)

## License
Apache-2.0
