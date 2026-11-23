# 变更记录

只记**用户看得见**的变化：新增能力、口径变化、破坏性改动。内部重构、调参过程、
被否决的实验不写在这里（它们在各文档与 `bench-tuning.md`）。

## v0.1.0 · 首发（2026-11-29）

本地优先的 agent 记忆层，第一次发布。产物是纯静态二进制（五平台 + Windows zip，均 ≤20 MB），
解包后 `mnemo setup` 一条命令即可接进 pi / Claude Code / Codex。

### 它解决什么

会话记录是纯文本日志，`grep` 能回答"某个词在哪出现过"，回答不了"那次我们为什么这么定"。
mnemo 把会话记录索引进一个 SQLite 文件，用一条 MCP 工具把下面这些找回来：

| 问题 | 入口 |
|---|---|
| 那次为什么这么定 | `reflect`（抽取式摘要 + 笔记/页/过程三级证据，零模型） |
| 同一件事现在是什么状态（改过几次） | 事实层双时间轴，`fact ls --at 2026-03` |
| 这周定下了什么 / 交给谁 | `recap` · `brief` · `handoff` · `wip` |
| 这一行代码是谁、为什么改的 | `blame` · `trail` · `origin`（sha → 会话 → 那句提问） |
| 上次这个报错怎么修的 | `friction`（按错误指纹聚类）+ `fix` |

### 两档

- **base（默认）**：召回全程不调模型、不联网，就是一次 SQLite 查询。
  needles-950 上 p50 12 ms / p95 55 ms；`setup` 完就能用，零配置。
- **pro**：多一层 embedding（本机 0.6B 或任意 OpenAI 兼容端点），主链路 p50 14 ms。
  两档召回同跑的差别只在复述类：中文复述 5/13/18 → **10/21/27**，英文复述 26/34/42 → **29/41/47**；
  精确标识符、跨语言、笔记层一条不动。

要花模型钱的能力（`--deep` 重排、笔记改写、事实抽取、模型写页）全部是**离线两段式**：
`export` → 你自己的批处理 → `import`，运行时一秒都不花；且默认关。

### 已知短板

- **复述类靠离线腿**：中文靠合成问、英文靠关键词通道，都要先跑一次模型铺数据
  （`synth export` → 批处理 → `synth import`）。base 档没有向量，这两条就是承重墙。
- **`--deep` 很贵**：≈16 s/查询，只能显式调用或离线预热（`mnemo deep cache`）。
- **长会话画像会平均**：过表达是真信号，压它反而掉分（试过，已回滚）。
- **不做的方向**：知识图谱、让向量做主判据、把文档命中混进会话排名、定时任务 ——
  理由与数字见 `docs/设计取舍.md` 与 README §九。

### 安装

```bash
# macOS / Linux
curl -fsSL https://raw.githubusercontent.com/nekoleamo/mnemo/main/scripts/install.sh | sh
# Windows
iwr -useb https://raw.githubusercontent.com/nekoleamo/mnemo/main/scripts/install.ps1 | iex
# 或从本页产物手动装：校验 SHA256SUMS 后取里面的二进制
```

`mnemo setup` 会探测本机的 pi / Claude Code / Codex 会话目录，登记来源、跑首索引、
把 MCP 配置幂等地写进已装的 harness（改前备份 `.mnemo.bak`），最后体检。

### 升级

换掉二进制就行，库由二进制自己升（`PRAGMA user_version` 迁移链，一版一段增量 SQL）。
要改库时会先做 `VACUUM INTO` 一致快照（保留最近 2 份），快照失败就不迁移；回滚 = 把快照拷回原位。

### 这一版的口径说明

- 评测集不随仓库发布（从真实会话造，含个人路径与标题）；要复现就在自己的语料上
  `mnemo bench needles` 造一份。别人的分数只在分母相同时才有意义。
- 文档里出现的 `858/783`、`669/674` 等旧数字是 2026-11-28 真值清洗**之前**的分母，
  只能比"同一行内的相对变化"；当前基线见 README §四。
