# 让 agent 自己配 mnemo（无人值守配置手册）

> 数字（hit@k / 延迟 / 体积）只认 [实测与基线.md](实测与基线.md)：本文出现的读数都是「当时那次实验」，各带集名或日期；两套数并存时按基线页算现状。

给**能跑命令的 agent**（Claude Code / Codex / pi / 自研 harness / CI 脚本）看的一页。
人手动配置看 [教程.md](教程.md) 与 [命令参考.md](命令参考.md)，档位差异看 [架构-档位边界.md](架构-档位边界.md)。

目标：从「二进制装好了」推到「能用」，并在需要时开 pro —— 全程非交互、幂等、可重跑、每一步都能判定成败。

---

## 0. 四条铁律

1. **只跑幂等命令**。本文出现的命令重复执行都安全（`setup` / `model set` / `doc roots add` / `vector build` 都是幂等的）。
2. **先读后写**。任何写操作前先查现状（JSON 出口见 §2），不要凭"应该是这样"去覆盖用户配置。
3. **不碰凭据**。`MNEMO_EMBED_KEY` 只从环境变量读，**永远不要**把它写进库、写进仓库、写进日志或回显。
4. **花钱的能力默认不开**。`llm_cmd` 会让 mnemo 执行批处理命令（可能计费），只在用户明确要求时配置。

---

## 1. 决策树（agent 照这个顺序判断）

```
① mnemo version？                 → 没有：按 README「安装」那张表装（curl/iwr），或问用户要不要装
② mnemo status --json？           → 失败:「找不到库」→ 走 ③；成功: 有 sources 吗？
③ mnemo setup --json             → 一次搞定：探测源 + 首索引 + 写 MCP 配置 + 装钩子/技能
④ 会话数 = 0？                    → 是：问用户 harness 会话目录在哪 → init --pi-root/--claude-root <目录>
⑤ 用户要 pro 吗？                 → 否：结束（base 档零模型，已全自动）
⑥ mnemo model set embed_url …    → 还要 embed_model（没有默认值）；线上服务再要 key 环境变量
⑦ mnemo vector build             → 建首轮向量（之后维护自动补）
⑧ 用户要 llm_cmd 吗？             → 配了才开那几步；不配就别开（开了也不会跑）
⑨ 验收：mnemo doctor --json      → problems 为 0（或只剩"可选缺口"）才算完成
```

---

## 2. JSON 出口（agent 只依赖这些，别去解析人看的表格）

| 命令 | 你会得到 |
|---|---|
| `mnemo setup --json` | `{db, sources[], indexed_events, templates, sessions, events, notes, mcp_written[], warnings[]}` |
| `mnemo status --json` | 库路径/大小/schema/档位 + 各采集源健康（会话数、上次成功索引） |
| `mnemo doctor --json` | `{problems, ok, checks[]{level,text}}`；**problems > 0 时退出码非 0** |
| `mnemo config dump` | 整机配置快照（给 GUI/脚本的数据契约 v1） |
| `mnemo model ls --format json` | 能力表（`capabilities[]`：`Key/Enabled/Available/NeedsModel/Fields`）+ `config[]` + `tier` |
| `mnemo llm status --json` | 六步两段式能力：`channel`（llm_cmd / endpoint / 空）· `ready` · `blocked` · `pending` · `quota` |

判定约定：**`doctor --json` 的 `problems` 是唯一权威**，别用"输出里没有 ❌"来猜。

---

## 3. 标准流程（可直接照抄）

```bash
# ① 现状
mnemo version
mnemo status --json 2>/dev/null || echo "NO_DB"

# ② 起步（幂等；--no-mcp 只在用户明确说"别动我的配置"时加）
mnemo setup --json

# ③ 没探到会话目录时（用户告诉了你路径）
mnemo init --pi-root "$HOME/.pi/agent/sessions" --claude-root "$HOME/.claude/projects"
mnemo index --source pi
mnemo synth rules          # 零模型，几百毫秒，base 档表达类查询的主力

# ④ 可选：文档层（把仓库文本挂进召回尾部）
mnemo doc roots add .      # 幂等

# ⑤ pro（只有用户要求时）
mnemo setup --tier pro --embed-url http://127.0.0.1:18201 --embed-model <模型名>
mnemo model test vector-embed     # 真 ping 一次；失败就别继续
mnemo vector build                # 首轮向量；之后维护自动补

# ⑥ 两段式能力：两条通道任选其一
#    通道 A（优先）：你自己的批处理命令（谁执行谁付费，可审计）
mnemo model set llm_cmd '<你的批处理命令> {in} {out}'
#    通道 B：内置端点（不用写脚本；mnemo 自己发请求，只在离线批里）
mnemo model set llm_endpoint https://api.example.com/v1
mnemo model set llm_model <模型名>
#     线上服务再加：export MNEMO_LLM_KEY=…   （本机 llama.cpp / ollama 不需要）
#     每轮调用上限：mnemo model set llm_max_calls 6

mnemo model on synth-generate     # 或 fact-extract / card-refine / page-llm
mnemo model test synth-generate   # 探活：会告诉你走的是哪条通道
mnemo llm run --dry               # 先看会做什么（不调模型）
mnemo llm run                     # 真跑一轮；之后维护每轮自动跑（限量）

# ⑦ 验收
mnemo doctor --json
mnemo recall "随便一个具体词"       # 冒烟：应能看到命中或明确"没有"
```

---

## 4. 每步怎么判定成败

| 步骤 | 成功信号 | 失败时怎么办 |
|---|---|---|
| `setup --json` | `sessions > 0`，`warnings` 为空 | 有 `warnings` → 原样回给用户，不要自己发挥 |
| `init --pi-root` | `status --json` 里该源 `sessions > 0` | 目录不存在/不是 NDJSON → 问用户，别猜路径 |
| `model test vector-embed` | 打印"embedding 可用：URL · 模型" |
| `model test synth-generate` | 打印"通道 llm_cmd 可用"或"通道 endpoint 可用：地址 · 模型" | 本地服务没起 / 地址写错 / key 未 export —— 三条分别报给用户 |
| `vector build` | 打印"已写入 N 个会话 / M 段向量" | 报"还没配 embedding 目标"= 漏了 `embed_url/embed_model` |
| `llm run --dry` | 每项一行"待处理 N（…）" | 全部"能力没开/没配 llm_cmd"= 用户还没准备好 |
| `doctor --json` | `problems == 0` | 按 `checks[]` 里 `level=warn` 的 `text` 逐条处理 |

---

## 5. 常见故障（照表答，不要现编）

| 输出 | 真实原因 | 正确动作 |
|---|---|---|
| `找不到库 …（先 mnemo setup 或 mnemo init）` | 只读命令不会替你建库 | 跑 `mnemo setup`（不是 `init --db` 随便造一个库） |
| `⚠ 没探测到任何已知 harness 的会话目录` | 路径不是 pi/claude/codex 默认位置 | 问用户目录；或写 `~/.mnemo/sources/*.yaml`（一次） |
| `pro 档 embedding 不可用` / `还没配 embedding 目标` | 没有默认值了（v0.2.0 起） | `model set embed_url` + `model set embed_model`，再 `model test vector-embed` |
| `线上服务会 401` | `MNEMO_EMBED_KEY` / `MNEMO_LLM_KEY` 没 export | 让用户自己 export（**你不要替他写进任何文件**） |
| `端点返回 429（限流）` | 端点通道调用太密 | 调小 `llm_max_calls`，或改用 `llm_cmd` 批处理 |
| `库比二进制新` | 装的是旧版二进制、库被新版升过 | 换新二进制；**不要** `db repair`/重建库 |
| `PATH 里的 mnemo 指向 …（与当前运行的不是同一个）` | 两个版本并存 | 用绝对路径调用，或让用户统一 PATH |
| `tier=pro 但库里没有会话向量` | 切了档没建向量 | `mnemo vector build` |

---

## 6. 禁区（做了就是事故）

- ❌ 不要 `sqlite3` 直接改库、不要手改 `schema`、不要删 `mnemo.db`（用户的历史只能重建、不能追回）
- ❌ 不要 `--hard` 删任何东西（`forget … --hard`、`db prune --yes`）——必须用户明确要求
- ❌ 不要把 key/token 打印、写文件、写进 `mnemo model set` 的值（只存"key 在哪个环境变量"）
- ❌ 不要在 `base` 档开模型能力（`tier.Allows` 会拒；绕过它等于破坏"零模型"承诺）
- ❌ 不要替用户造会话数据来"让功能有输出"（评测/召回结果会因此失真）
- ❌ 不要调高 `llm_max_calls` 或开四个两段式能力来"让结果更丰富" —— 那花的是用户的钱；
  要用 `mnemo llm run --dry` 先报"会做什么、几条"，等用户点头
- ❌ 不要重跑 `bench sweep` 来"刷分"（评测集与语料绑定，刷了等于污染）

---

## 7. 给人用的一句话 prompt

> 帮我配置 mnemo：先 `mnemo version`/`mnemo status --json` 看现状，缺库就跑 `mnemo setup --json`；
> 然后跑 `mnemo doctor --json`，把 `problems` 里每一条按 `docs/agent-自动配置.md` §5 处理；
> 要不要 pro 由我决定（pro 需要 embedding 地址与模型名，我会给）；不要碰我的 key，也不要删数据。

---

## 8. 结论层可导出（给"我要看文件"的用户）

```bash
mnemo export --md ./memory        # 笔记/页/事实 → 带 frontmatter 的 markdown（只读，不写库）
```

导出目录可以直接 `git add`；笔记文件里有 `[[note-N]]` 形式的边，编辑器里能跳。
**不要**把导出的 markdown 当成"另一份真相"去手改 —— 库才是真相，改完记得 `mnemo note edit`。

## 9. 与界面的关系

`mnemo ui`（`127.0.0.1:18400`）是同一套数据的只读界面，写操作要二次确认（CSRF）。
agent 不需要开界面；两者改的是同一个库、同一份 meta，谁先改谁生效（读 `mnemo config dump` 复核即可）。
