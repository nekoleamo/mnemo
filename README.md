# mnemo

[![ci](https://github.com/nekoleamo/mnemo/actions/workflows/ci.yml/badge.svg)](https://github.com/nekoleamo/mnemo/actions/workflows/ci.yml)

**本地优先的 agent 记忆层。** 把 pi / Claude Code / Codex / 任何 NDJSON harness 的会话记录索引到一个
SQLite 文件里，之后只靠一个 MCP 工具，就能把「我以前是不是问过这个」「当初为什么这么定」
「这行代码是谁改的」找回来 —— 不联网、不常驻，库就是一个文件，能删也能备份。

- **base 档全程不碰模型**：召回就是一次 SQLite 查询，needles-950 上 p50 **12 ms** / p95 **55 ms**。
- **pro 档只多一层 embedding**：本机 0.6B 或任意 OpenAI 兼容端点，主链路 p50 **14 ms**（还是同一份语料）。
- **单文件库**：`~/.mnemo/mnemo.db`（WAL），可备份、可删除、可重建；二进制 **16.7 MB**，堆上限 **96 MiB**
  （`debug.SetMemoryLimit`），直接依赖 **6 个**（纯 Go，无 cgo）。
- **单工具 MCP**：整个 `tools/list` 只有 **632 B**（八个 `mode` 加一个 `deep` 开关都在里面），
  不占 agent 的上下文预算；写回也只有一条路（`mode=remember`，落成 pending 笔记）。

> 想从零装好并接进 agent → [docs/教程.md](docs/教程.md) · 想查某个命令怎么写 → [docs/命令参考.md](docs/命令参考.md)
> 想自己量（造集、评测纪律、已被验证没用的方向）→ [docs/方法-评测与调参.md](docs/方法-评测与调参.md)

---

## 一、记忆不是日志搜索

会话记录是纯文本日志：`grep` 能回答"某个词在哪出现过"，回答不了**"那次我们为什么这么定"**。

| 你真正要问的 | `grep` 会话日志 | 通用 RAG（向量库） | mnemo |
|---|---|---|---|
| 某个词在哪出现过 | ✅ | ✅ | ✅ |
| 那次我们**为什么**这么定 | ❌ | 只能算半个：只有相似文本，没有"结论"这一层 | ✅ `reflect`：笔记 → 页 → 过程，三级证据 |
| 同一件事**现在**是什么状态（改过三次） | ❌ | ❌ | ✅ 事实层双时间轴（旧事实写 `invalid_at`） |
| 这周定下了什么 / 要交接给谁 | ❌ | ❌ | ✅ `recap` · `brief` · `handoff` · `wip` |
| 这一行代码是谁、为什么改的 | 只能算半个（`git blame` 只给 sha） | ❌ | ✅ `trail` · `blame` · `origin`（sha → 会话 → 那句提问） |
| 上次这个报错怎么修的 | 只能算半个（搜得到，只是混在几万条里） | 碰运气 | ✅ `friction` 按错误指纹聚类，再 `fix` |

还有一条不在表里，但同样关键：base 档不联网、不调模型，库就是一个能随手删掉的文件 ——
通用 RAG 做不到这一点，它要向量库，还要一个模型服务一直开着。

三条红线，所有取舍都在这三条之内：

| 红线 | 为什么 |
|---|---|
| 运行时**不调模型**（base 档） | 否则每次召回都得等模型，还得常驻一个推理进程 |
| 二进制 ≤20 MB（实测 16.7 MB）、堆 ≤96 MiB | 它跟着每个 agent 一起跑，不能变成第二个 Ollama |
| 召回不调模型、p95 ≤80 ms | 记忆查询就卡在对话主链路上，没时间等 |

## 二、特色

| 特色 | 在 mnemo 里长什么样 |
|---|---|
| **两档是一张"能力表"，不是文档约定** | `internal/tier` 里登记过的能力才允许调用；`mnemo model ls` 用一张表说清「能力 · 状态 · 档位限制 · 配置项」。base 档想调模型，挡它的是代码，不是自觉 |
| **一条数据流，派生层全部可重建** | 原文（events / sessions）→ 派生层（合成问 / 会话卡 / 页 / 向量）→ 召回。派生层坏了就重建，覆盖率由 `doctor` 报，重建不动原文 |
| **结论层可写回，但默认是 `pending`** | 笔记 / 事实 / 页 / 卡四条路。`fact build` 的写路径分**四种结局**（add / update / delete / noop，每条都要给出处）；模型写下的结论一律先落 `pending`，人 `accept` 之后才进召回 —— 否则 agent 一次误判，就会把自造的记忆当成历史证据读回去 |
| **「当初为什么这么定」零模型作答** | `reflect` 给的是抽取式摘要加三级证据（笔记 → 页 → 过程）：宁可给一份能核对的清单，也不编一句流畅的假话 |
| **双时间轴：会话时间 + 代码时间** | `facts.valid_at/invalid_at` 回答"当时是什么状态"（`fact ls --at 2026-03`）；`blame` / `trail` / `origin` / `review` 把 git sha 接回会话与提问 |
| **保鲜顺带做，没有 cron、没有常驻进程** | 挂在 `inject` / `mcp` 上，有人在用就在维护；三道闸（间隔、新会话数、过期比例）按代价从低到高排 |
| **隐私只在一处把关** | 入库那一刻就打码（key / token / 私钥 → `sk-1…f9a2`）；key 本身永不入库，库里只记"它放在哪个环境变量"；`forget --hard` 连正文和派生层一起删；`sync` 只搬结论层，不搬原始会话 |
| **单工具 MCP，632 B** | 八个 `mode`（recall / context / fix / orient / blame / reflect / status / remember）加一个 `deep` 开关，全塞进一个工具；默认路径每轮不多花一个字节 |
| **文档层走独立入口，不挤排名** | 仓库文本的命中挂在尾部、不占名额；一旦混进会话排名，精确集要掉几十条 |
| **换语言、换域只改一份 yaml** | 域包里放的是结论标记词、kind 类型、needle 模板、文档扩展名（`mnemo domain new/validate/use`） |

## 三、两档：base 与 pro

**base** = 零模型、零网络，装完就能用；**pro** = 多一层 embedding（外加可选的两段式模型能力）。
两档在同一份语料、同一天跑出来的对比（2026-11-29 旧分母：593 会话 / 22.1 万事件 / 856 MB 库）。
⚠ 下表是那一次的快照，分母与现在不同；**现值与唯一出处是 [docs/实测与基线.md](docs/实测与基线.md)**，
两批数不要混比（needles 这里 n=689 是旧分母，现值 n=688）。

| | base | pro |
|---|---|---|
| 召回要不要调模型 | 不调（零模型、零网络） | 只调 embedding（一次 HTTP：本机 0.6B ≈200 MB，或线上端点） |
| 额外依赖 | 无 | 一个 OpenAI 兼容的 embedding 端点 |
| 要配什么 | `mnemo setup` 一条命令 | 多两条命令：`--embed-url/--embed-model` 和 `mnemo vector build` |
| 召回 p50 / p95（needles-950, n=689） | **12 / 55 ms** | **14 / 55 ms** |
| 中文复述（paraphrase-60, n=28） | 5 / 13 / 18 | **10 / 21 / 27** |
| 英文复述（en-holdout, n=58） | 26 / 34 / 42 | **29 / 41 / 47** |
| 精确标识符（needles-950） | 637 / 642 / 642 | 637 / 642 / 642（**一条都没多**） |
| 中英混问（xling-69）/ 笔记层（notes-20） | 39/39/39 · 10/10/10 | 39/39/39 · 10/10/10 |
| 要花模型钱的能力（`--deep` / 笔记改写 / 事实抽取 / 模型写页） | ❌ 档位直接拒绝 | ✅ 可选，全部走**离线两段式**，运行时一秒都不花 |
| 适合谁 | 只想在本机跑，在意资源和隐私 | 手上有 embedding 服务，且"换个说法也能找到"很重要 |

哪些能力开着、哪些默认关、哪些实测**不该**开，见 [docs/架构-档位边界.md](docs/架构-档位边界.md)；
换成 4B 或换成线上 embedding 的收益与坑，见 [docs/embedding-选型.md](docs/embedding-选型.md)。

### 最容易搞错的一件事：base 档靠什么撑住复述类

消融必须两档各跑一遍才看得见 —— 只在 pro 档测，会得出"这条通道可以删"的相反结论（我们踩过）：

| 离线腿（零模型，运行时只读） | 关掉之后（@1/@3，2026-11-28 消融口径） |
|---|---|
| 中文合成问（模板 + doc2query） | paraphrase **5/13 → 1/7** |
| 英文关键词通道（`source=doc2query-en`，离线跑一次模型写好） | en-holdout **25/34 → 0/2** |

这两条在 pro 档里测不出作用（向量把同一批会话又捞了一遍），可 base 档一旦没有它们就崩。
反过来也成立：标题伪文档通道只在 pro 档 +4 @1，base 档一点不动 ——
一条通道值多少，取决于别的通道先交给它什么候选。

```bash
mnemo setup                                                            # base：零配置
mnemo setup --tier pro --embed-url http://127.0.0.1:18201 \
     --embed-model Qwen3-Embedding-0.6B && mnemo vector build          # pro：多这两条
mnemo model ls                                                         # 现在开着什么、缺什么
```

八套集的完整数字（含分母口径、延迟、注入、外部基准）与"有数字支撑的负结果"见
[docs/实测与基线.md](docs/实测与基线.md) —— 那是**数字口径的唯一出处**，本 README 只留定位与用法。

## 四、安装与上手

| 方式 | 命令 | 状态 |
|---|---|---|
| curl（macOS / Linux） | `curl -fsSL https://raw.githubusercontent.com/nekoleamo/mnemo/main/scripts/install.sh \| sh` | ✅ |
| iwr（Windows） | `iwr -useb https://raw.githubusercontent.com/nekoleamo/mnemo/main/scripts/install.ps1 \| iex` | ✅ |
| Homebrew（macOS / Linux） | `brew install nekoleamo/mnemo/mnemo` | ✅ tap：`nekoleamo/homebrew-mnemo` |
| Scoop（Windows） | `scoop bucket add mnemo https://github.com/nekoleamo/scoop-mnemo` 然后 `scoop install mnemo` | ✅ bucket：`nekoleamo/scoop-mnemo` |
| 手动（离线） | 下 `mnemo_<版本>_<os>_<arch>.tar.gz`，`shasum -a 256 -c SHA256SUMS` 后取里面的二进制 | ✅ 见 Releases |
| 源码 | `go build -trimpath -tags nofips -ldflags="-s -w" -o ./bin/mnemo ./cmd/mnemo` | ✅ 可用 |

Homebrew tap 与 Scoop bucket 是两个小仓库，里面只有渲染出来的清单（由主仓的
`scripts/gen-packaging.sh` 生成，版本号与 sha256 都取自当次 release）：
[`homebrew-mnemo`](https://github.com/nekoleamo/homebrew-mnemo) ·
[`scoop-mnemo`](https://github.com/nekoleamo/scoop-mnemo)。

两个脚本干的是同一件事：认平台 → 下产物 → **校验 SHA256** → 装进 PATH（装不进 `/usr/local/bin` 就装到 `~/.local/bin`）。
可选 `--version vX.Y.Z` / `--prefix <目录>` / `--repo <a/b>`；镜像地址用 `MNEMO_BASE` 覆盖。

```bash
mnemo setup      # 探测 harness → 登记源 → 首索引 → 写 MCP 配置 → 体检（幂等）
mnemo doctor     # 全绿 exit 0；--json 给 agent
```

`setup` 会探测 `~/.pi/agent/sessions`、`~/.claude/projects`、`$CODEX_HOME/sessions`，
把探测到的源登记进库、跑一遍首索引（实测 482 会话 / 17.9 万事件 / 1 分 21 秒），
再把 `mnemo` 幂等地写进已装 harness 的配置（pi / Claude Code / Gemini CLI 的 JSON、
Codex CLI 的 TOML，改前备份 `.mnemo.bak`）。

挂进支持 MCP 的 agent（`setup` 会替你写这一段）：

```json
{ "mcpServers": { "mnemo": { "command": "/Users/you/.local/bin/mnemo", "args": ["mcp"] } } }
```

**让 agent 自己配**：把 [docs/agent-自动配置.md](docs/agent-自动配置.md) 丢给它 —— 里面有决策树、
幂等命令序列、`--json` 出口、故障对照表，还有"不许碰 key / 不许删数据"的禁区。

**不随仓库分发的三样**（`.gitignore` 里有注释，别以为 clone 时少文件了）：

| 不分发 | 为什么 |
|---|---|
| `mnemo.db` | 会话原文是本机隐私；`mnemo index` 从你自己的 harness 目录重建 |
| `bench/golden/*.jsonl` | 评测集从**真实会话**造，含个人路径和会话标题；生成器在代码里（`mnemo bench needles`） |
| `dist/`、`bin/` | 发布产物；`scripts/package.sh` 一条命令重造，CI 跑的也是同一条命令 |

### 升级与回滚

换掉二进制就行，库由二进制自己升（`PRAGMA user_version` 只表示“这份库对齐到哪一版”，结构靠幂等加列 + 补建缺对象对齐）：

- **要改库时先自动快照**：`<库目录>/.backups/mnemo-pre-v<旧版本>-<时间>.db`（保留最近 2 份，
  `VACUUM INTO` 一致快照）；快照失败就不迁移 —— 回滚 = 停进程，把快照拷回原位。
- **库比代码新时什么都不做**：临时跑一次旧二进制，不会被打回旧 schema，也不会掉表。
- **只保证兼容上一版库**：升级测试拿上一个版本的 `schema.sql` 当起点（`internal/store/testdata/schema_v14_release.sql`），
  升到最新版后**列集合与对象集合都与空库逐一对齐**。更老的库先用旧二进制升一次。
- **对齐只补不删**：加列用 `ADD COLUMN`、缺的表/索引/触发器按 `schema.sql` 补建；
  不 drop、不重建，你自建的表和数据不受影响。
- 实在不想让它动库：`MNEMO_NO_PREBACKUP=1` 只跳过快照（不推荐），或者先 `mnemo db backup`。

其余运维动作（备份、裁剪、压缩、跨机同步、图形界面、排障）见 [docs/教程.md](docs/教程.md) §12~§13。

## 五、架构：一条数据流，派生层可重建

```
会话日志（pi / claude / codex / 任意 NDJSON：一份 yaml 声明）
   │  adapters + ingest（内联 2 KB，超出走 event_blobs + zstd）
   ▼
events / sessions  ──────────────┐
   │                             │
   ├─ synth rules / doc2query   │  派生层（可重建，doctor 报覆盖率）
   ├─ 会话卡（零模型摘要）      │
   ├─ 派生页（项目+时间窗分组）  │
   ├─ 向量（pro 档 embedding）  │
   ▼                             ▼
召回（多信号族 → 加权 RRF → 会话聚合 → 片段可读化）
   │
   ├─ 笔记层（人写 / 零模型抽取 / LLM 离线改写）
   ├─ 页层（会话聚合，给人看，不参与排名）
   ├─ 事实层（有出处、会被取代；只进 reflect，不参与排名）
   └─ 文档层（独立入口，命中挂尾不占名额）
   ▼
MCP 单工具 / inject 一小段文本
```

| 关键设计 | 依据 |
|---|---|
| 多信号族（词法 / n-gram / CJK bigram / 合成问 / 向量 / 笔记 / 页 / 文档尾）**互不知道彼此**，最后由融合层统一收口 | 加通道不该动别人的代码 |
| 加权 RRF 融合，权重是**先验**、也可校准（`bench calibrate`） | 换了域，权重必须能重来 |
| 文档命中**挂尾不占名额**，聚类派生页**不参与召回** | 混排：精确集 858 → 783；聚类页进排名：859 → 849 → 812 |
| 写页用抽取式，不用模型写 | 盲评 1.80 vs 1.60（能核对的清单 > 流畅的概括） |
| 片段可读化（结构化 payload 换成可读事件） | 否则注入一屏 `{"command":…` |

每个环节的算法（输入 / 输出 / 参数 / 泛化点）见 [docs/通用算法.md](docs/通用算法.md)。

## 六、文档地图

| 文档 | 读它解决什么 |
|---|---|
| [docs/命令参考.md](docs/命令参考.md) | **全量命令表**（首屏 27 条 + 第二屏 12 条）、子命令与常用 flag |
| [docs/教程.md](docs/教程.md) | 从零到接入的完整流程（含每步真实输出、排障、备份迁移、忘掉与脱敏） |
| [docs/方法-评测与调参.md](docs/方法-评测与调参.md) | 怎么造集（真值唯一法）、评测纪律、已验证无效的方向 |
| [docs/实测与基线.md](docs/实测与基线.md) | **数字口径的唯一出处**：八套集的两档基线、延迟/注入/外部基准、有数字支撑的负结果 |
| [docs/架构-档位边界.md](docs/架构-档位边界.md) | base/pro 能力表的由来与守卫 |
| [docs/embedding-选型.md](docs/embedding-选型.md) | 0.6B / 4B / 线上对比，并发度的反直觉结论 |
| [docs/通用算法.md](docs/通用算法.md) | 每个处理环节的算法 + 本地假设审计表 |
| [docs/保鲜自动化.md](docs/保鲜自动化.md) | 保鲜：什么时候刷新、为什么不做定时任务 |
| [docs/设计取舍.md](docs/设计取舍.md) | 写路径四种结局 / 双时间轴 / 笔记链接 / importance / 周报：做了什么、为什么、数字、不做什么 |
| [docs/外部文档层.md](docs/外部文档层.md) | 文档检索为什么必须独立入口 |
| [docs/环境变量.md](docs/环境变量.md) | 全部 `MNEMO_*` 键（含排序旋钮注册表和运维覆盖） |
| [docs/agent-自动配置.md](docs/agent-自动配置.md) | 给 agent / CI 的无人值守配置手册（决策树、幂等序列、JSON 出口、故障表、禁区） |
| [docs/README.md](docs/README.md) | 文档地图（按「你想解决什么」组织） |
| [packaging/README.md](packaging/README.md) | 分发渠道：脚本 / 手动 / brew / scoop 各怎么出清单 |

明确不做的清单（附理由，避免反复重开）见 [docs/设计取舍.md](docs/设计取舍.md) §3。

## 七、开发

```bash
go test ./...                # 全包全绿（全量约 60 s）
go vet ./... && staticcheck ./... && gofmt -l .
bash scripts/package.sh v0.2.0       # 五平台 tar.gz + Windows zip + SHA256SUMS → dist/（超 20 MB 会 fail）
bash scripts/gen-packaging.sh v0.2.0 # 渲染 brew formula / scoop 清单
bash scripts/run-eval-ext.sh         # 外部基准（LongMemEval-S / LoCoMo）：需要自备数据集，缺就 skip
```

**约定**：

- 新增召回通道前，先读 [docs/方法-评测与调参.md](docs/方法-评测与调参.md) §三（已验证无效的方向，别重开）
- 改权重或阈值要写清「先验 + 校准流程」，不能只写一个数
- 改行为要同时跑全量评测集、`bench inject --save` 和 `bench verify`，**两档各跑一遍** —— 口径没变，才算没变

## License

Apache-2.0
